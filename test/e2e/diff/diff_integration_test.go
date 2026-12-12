//go:build integration

// Package diff runs the same git operations against stock git http-backend and against GitDB
// and compares what the client sees: exit codes, per-ref push status, the refs left behind,
// and the raw report-status (plan §4.7, M1.T2).
package diff

import (
	"context"
	"crypto/sha1" // #nosec G505 -- git's pack trailer is SHA-1
	"fmt"
	"io"
	"net/http"
	"net/http/cgi" // #nosec G504 -- Go ≥ 1.6.3; serves stock git http-backend in tests
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/hyperspike/gitdb/internal/gitexec"
	"github.com/hyperspike/gitdb/internal/testcluster"
)

func TestMain(m *testing.M) { os.Exit(testcluster.Main(m)) }

type gitc struct {
	t   *testing.T
	git *gitexec.Runner
}

func (g *gitc) try(dir string, args ...string) (stdout, stderr string, err error) {
	g.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	var out, errb strings.Builder
	full := append([]string{"-c", "core.askPass=false", "-c", "credential.helper=", "-c", "user.name=d",
		"-c", "user.email=d@example.com", "-c", "init.defaultBranch=main", "-c", "core.hooksPath=/dev/null"}, args...)
	err = g.git.Run(ctx, gitexec.Cmd{Dir: dir, Args: full, Stdout: &out, Stderr: &errb})
	return out.String(), errb.String(), err
}

func (g *gitc) run(dir string, args ...string) string {
	g.t.Helper()
	out, errs, err := g.try(dir, args...)
	if err != nil {
		g.t.Fatalf("git %v: %v\n%s%s", args, err, out, errs)
	}
	return strings.TrimSpace(out)
}

// commit writes files and commits them on top of parent ("" = a root commit).
func (g *gitc) commit(dir, parent string, files map[string]string, msg string) string {
	g.t.Helper()
	var entries []string
	if parent != "" {
		for _, l := range strings.Split(g.run(dir, "ls-tree", parent), "\n") {
			if l == "" {
				continue
			}
			name := l[strings.Index(l, "\t")+1:]
			if _, over := files[name]; !over {
				entries = append(entries, l)
			}
		}
	}
	for name, body := range files {
		f := filepath.Join(dir, ".diffblob")
		if err := os.WriteFile(f, []byte(body), 0o600); err != nil {
			g.t.Fatal(err)
		}
		entries = append(entries, "100644 blob "+g.run(dir, "hash-object", "-w", f)+"\t"+name)
	}
	slices.Sort(entries)
	tree := g.mktree(dir, strings.Join(entries, "\n")+"\n")
	args := []string{"commit-tree", tree, "-m", msg}
	if parent != "" {
		args = append(args, "-p", parent)
	}
	return g.run(dir, args...)
}

func (g *gitc) mktree(dir, in string) string {
	g.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	var out, errb strings.Builder
	if err := g.git.Run(ctx, gitexec.Cmd{Dir: dir, Args: []string{"mktree"}, Stdin: strings.NewReader(in), Stdout: &out, Stderr: &errb}); err != nil {
		g.t.Fatalf("mktree: %v %s", err, errb.String())
	}
	return strings.TrimSpace(out.String())
}

// side is one server under test.
type side struct {
	name string
	url  func(repo string) string // a URL with credentials, for git
	mk   func(repo string)        // creates an empty repo
}

// stock serves bare repos under root with git http-backend through net/http/cgi.
func stock(t *testing.T, g *gitc) side {
	root := t.TempDir()
	execPath := g.run(".", "--exec-path")
	h := &cgi.Handler{
		Path: filepath.Join(execPath, "git-http-backend"),
		Env: []string{"GIT_PROJECT_ROOT=" + root, "GIT_HTTP_EXPORT_ALL=1", "REMOTE_USER=diff",
			"HOME=" + t.TempDir(), "GIT_CONFIG_NOSYSTEM=1"},
	}
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return side{
		name: "stock",
		url:  func(repo string) string { return srv.URL + "/" + repo + ".git" },
		mk: func(repo string) {
			dir := filepath.Join(root, repo+".git")
			g.run(".", "init", "-q", "--bare", "--initial-branch=main", dir)
			g.run(dir, "config", "receive.advertisePushOptions", "true")
			g.run(dir, "config", "http.receivepack", "true")
		},
	}
}

// pushResult is what a client sees from one push.
type pushResult struct {
	ok     bool
	status []string // porcelain lines without reasons: flag, refspec, summary
	reason []string
	refs   string // ls-remote afterwards
}

var porcelainRe = regexp.MustCompile(`^(.)\t(\S+)\t(\[[^\]]+\]|[0-9a-f.+]+)(?: \((.*)\))?$`)

func parsePorcelain(out string) (status, reason []string) {
	for l := range strings.SplitSeq(out, "\n") {
		if m := porcelainRe.FindStringSubmatch(l); m != nil {
			status = append(status, m[1]+" "+m[2]+" "+m[3])
			reason = append(reason, m[4])
		}
	}
	return status, reason
}

// scenario: setup refspecs pushed (with --force) first, then the push under test.
type scenario struct {
	name  string
	setup []string
	push  []string // flags (with "-o" taking a value) and refspecs for "git push --porcelain <url>"
}

func TestDifferential(t *testing.T) {
	c := testcluster.New(t, testcluster.Options{Nodes: 3, Routers: 1})
	git, err := gitexec.New(context.Background(), gitexec.Options{Home: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	g := &gitc{t: t, git: git}
	src := t.TempDir()
	g.run(src, "init", "-q")

	// A — B — D (B and D are fast-forwards), and C diverging from A. Real file content so
	// updates go as thin packs.
	big := strings.Repeat("line of text that deltas well\n", 2000)
	A := g.commit(src, "", map[string]string{"README": "hello\n", "big.txt": big}, "A")
	B := g.commit(src, A, map[string]string{"big.txt": big + "more\n"}, "B")
	D := g.commit(src, B, map[string]string{"x": "x\n"}, "D")
	C := g.commit(src, A, map[string]string{"README": "diverged\n"}, "C")
	g.run(src, "tag", "-a", "-m", "release", "v1", B)

	scenarios := []scenario{
		{"create", nil, []string{A + ":refs/heads/main"}},
		{"create two", nil, []string{A + ":refs/heads/main", B + ":refs/heads/dev"}},
		{"fast-forward (thin pack)", []string{A + ":refs/heads/main"}, []string{B + ":refs/heads/main"}},
		{"non-fast-forward", []string{B + ":refs/heads/main"}, []string{C + ":refs/heads/main"}},
		{"force", []string{B + ":refs/heads/main"}, []string{"+" + C + ":refs/heads/main"}},
		{"delete", []string{A + ":refs/heads/main", A + ":refs/heads/dev"}, []string{":refs/heads/dev"}},
		{"delete missing", []string{A + ":refs/heads/main"}, []string{":refs/heads/nope"}},
		{"branch from existing objects", []string{B + ":refs/heads/main"}, []string{A + ":refs/heads/old"}},
		{"lease holds", []string{A + ":refs/heads/main"}, []string{"--force-with-lease=refs/heads/main:" + A, C + ":refs/heads/main"}},
		{"lease stale", []string{B + ":refs/heads/main"}, []string{"--force-with-lease=refs/heads/main:" + A, C + ":refs/heads/main"}},
		{"lease absent", []string{A + ":refs/heads/main"}, []string{"--force-with-lease=refs/heads/new:", B + ":refs/heads/new"}},
		{"atomic all ok", []string{A + ":refs/heads/main"}, []string{"--atomic", B + ":refs/heads/main", C + ":refs/heads/side"}},
		{"atomic one rejected", []string{B + ":refs/heads/main"}, []string{"--atomic", C + ":refs/heads/main", D + ":refs/heads/dev"}},
		{"non-atomic one rejected", []string{B + ":refs/heads/main"}, []string{C + ":refs/heads/main", D + ":refs/heads/dev"}},
		{"push options", []string{A + ":refs/heads/main"}, []string{"-o", "ci.skip", "-o", "note=x", B + ":refs/heads/main"}},
		{"quiet", []string{A + ":refs/heads/main"}, []string{"-q", D + ":refs/heads/main"}},
		{"tags", []string{A + ":refs/heads/main"}, []string{"refs/tags/v1:refs/tags/v1", A + ":refs/tags/light"}},
		{"tag update refused", []string{A + ":refs/heads/main", A + ":refs/tags/t"}, []string{B + ":refs/tags/t"}},
		{"funny refname", []string{A + ":refs/heads/main"}, []string{A + ":refs/heads/a..b"}},
		{"ref outside refs/", []string{A + ":refs/heads/main"}, []string{A + ":HEADX"}},
		{"delete current branch", []string{A + ":refs/heads/main", A + ":refs/heads/dev"}, []string{":refs/heads/main"}},
	}

	repos := make([]string, len(scenarios))
	for i := range scenarios {
		repos[i] = fmt.Sprintf("diff/s%02d", i)
		c.Seed(repos[i], false)
	}
	tok := c.Token("differ", "diff", "write")
	sides := []side{
		stock(t, g),
		{name: "gitdb", url: func(r string) string { return c.RepoURL(0, r, tok) }, mk: func(string) {}},
	}

	var report []string
	for i, sc := range scenarios {
		var res [2]pushResult
		for k, s := range sides {
			s.mk(repos[i])
			u := s.url(repos[i])
			if len(sc.setup) > 0 {
				g.run(src, append([]string{"push", "-q", "--force", u}, sc.setup...)...)
			}
			var flags, specs []string
			for j := 0; j < len(sc.push); j++ {
				a := sc.push[j]
				switch {
				case a == "-o":
					flags = append(flags, a, sc.push[j+1])
					j++
				case strings.HasPrefix(a, "-"):
					flags = append(flags, a)
				default:
					specs = append(specs, a)
				}
			}
			args := append(append([]string{"push", "--porcelain"}, flags...), u)
			out, _, err := g.try(src, append(args, specs...)...)
			res[k].ok = err == nil
			res[k].status, res[k].reason = parsePorcelain(out)
			res[k].refs = g.run(src, "ls-remote", u)
			if res[k].refs != "" {
				dst := t.TempDir()
				g.run(dst, "clone", "-q", "--mirror", u, ".")
				if out, errs, err := g.try(dst, "fsck", "--strict", "--no-dangling"); err != nil {
					t.Errorf("%s: fsck of a %s clone: %v\n%s%s", sc.name, s.name, err, out, errs)
				}
			}
		}
		var diffs []string
		if res[0].ok != res[1].ok {
			diffs = append(diffs, fmt.Sprintf("exit ok: stock %v, gitdb %v", res[0].ok, res[1].ok))
		}
		if !slices.Equal(res[0].status, res[1].status) {
			diffs = append(diffs, fmt.Sprintf("status:\n  stock %q\n  gitdb %q", res[0].status, res[1].status))
		}
		if res[0].refs != res[1].refs {
			diffs = append(diffs, fmt.Sprintf("refs:\n  stock %q\n  gitdb %q", res[0].refs, res[1].refs))
		}
		if !slices.Equal(res[0].reason, res[1].reason) {
			report = append(report, fmt.Sprintf("%s: reasons differ: stock %q, gitdb %q", sc.name, res[0].reason, res[1].reason))
		}
		if len(diffs) > 0 {
			t.Errorf("%s: %s", sc.name, strings.Join(diffs, "\n"))
		}
	}
	for _, r := range report {
		t.Log(r)
	}

	// Fetch: clone the same refs over protocol v0 and v2 from both, and compare what lands.
	fetchRepo := "diff/fetch"
	c.Seed(fetchRepo, false)
	var cloned []string
	for _, s := range sides {
		s.mk(fetchRepo)
		g.run(src, "push", "-q", s.url(fetchRepo), D+":refs/heads/main", C+":refs/heads/side", "refs/tags/v1:refs/tags/v1")
		for _, proto := range []string{"0", "2"} {
			dst := t.TempDir()
			g.run(dst, "-c", "protocol.version="+proto, "clone", "-q", "--mirror", s.url(fetchRepo), ".")
			got := g.run(dst, "for-each-ref", "--format=%(objectname) %(refname)")
			head := g.run(dst, "symbolic-ref", "HEAD")
			ls := g.run(dst, "-c", "protocol.version="+proto, "ls-remote", "--symref", s.url(fetchRepo))
			cloned = append(cloned, got+"\nHEAD "+head+"\n"+ls)
		}
	}
	for i := 1; i < len(cloned); i++ {
		if cloned[i] != cloned[0] {
			t.Errorf("clone %d differs from stock v0:\n%s\nvs\n%s", i, cloned[i], cloned[0])
		}
	}

	t.Run("raw report-status", func(t *testing.T) { rawReports(t, g, src, sides, c, A, B, C) })
}

// rawReports sends hand-built receive-pack requests (no side-band, so the report is plain
// pkt-lines) and compares the report-status bytes. git parses "unpack <status>" and each
// "ok <ref>" / "ng <ref> <reason>" line; it checks the reason only for display, so reasons
// are compared after the status word and ref, and logged when they differ.
func rawReports(t *testing.T, g *gitc, src string, sides []side, c *testcluster.Cluster, A, B, C string) {
	const zero = "0000000000000000000000000000000000000000"
	emptyPack := func() string {
		hdr := "PACK\x00\x00\x00\x02\x00\x00\x00\x00"
		sum := sha1.Sum([]byte(hdr)) // #nosec G401 -- git's pack trailer
		return hdr + string(sum[:])
	}()
	pkt := func(s string) string { return fmt.Sprintf("%04x%s", len(s)+4, s) }
	cases := []struct {
		name string
		cmds []string
		pack bool
	}{
		{"stale old", []string{C + " " + B + " refs/heads/main"}, true},
		{"create over existing", []string{zero + " " + B + " refs/heads/main"}, true},
		{"funny refname", []string{zero + " " + A + " refs/heads/x..y"}, true},
		{"delete with wrong old", []string{C + " " + zero + " refs/heads/main"}, false},
		{"mixed", []string{A + " " + B + " refs/heads/main", zero + " " + A + " refs/heads/bad..name"}, true},
		{"atomic mixed", []string{A + " " + B + " refs/heads/main", C + " " + B + " refs/heads/dev"}, true},
	}
	for i, tc := range cases {
		repo := fmt.Sprintf("diff/raw%02d", i)
		c.Seed(repo, false)
		var got [2]string
		for k, s := range sides {
			s.mk(repo)
			g.run(src, "push", "-q", s.url(repo), A+":refs/heads/main", A+":refs/heads/dev", B+":refs/heads/b")
			caps := "report-status"
			if strings.HasPrefix(tc.name, "atomic") {
				caps += " atomic"
			}
			var body strings.Builder
			for j, cmd := range tc.cmds {
				if j == 0 {
					cmd += "\x00" + caps
				}
				body.WriteString(pkt(cmd + "\n"))
			}
			body.WriteString("0000")
			if tc.pack {
				body.WriteString(emptyPack)
			}
			got[k] = post(t, s.url(repo)+"/git-receive-pack", body.String())
		}
		if norm(got[0]) != norm(got[1]) {
			t.Errorf("%s: report-status differs:\n  stock %q\n  gitdb %q", tc.name, got[0], got[1])
		} else if got[0] != got[1] {
			t.Logf("%s: reasons differ:\n  stock %q\n  gitdb %q", tc.name, got[0], got[1])
		}
	}
}

// norm keeps each report line's status word and ref, dropping ng reasons.
func norm(report string) string {
	var out []string
	for rest := report; len(rest) >= 4; {
		var n int
		if _, err := fmt.Sscanf(rest[:4], "%04x", &n); err != nil {
			return report
		}
		if n == 0 {
			out = append(out, "flush")
			rest = rest[4:]
			continue
		}
		if n > len(rest) {
			return report
		}
		line := strings.TrimSuffix(rest[4:n], "\n")
		if strings.HasPrefix(line, "ng ") {
			f := strings.SplitN(line, " ", 3)
			line = f[0] + " " + f[1]
		}
		out = append(out, line)
		rest = rest[n:]
	}
	return strings.Join(out, "|")
}

func post(t *testing.T, raw, body string) string {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	pw, hasPw := u.User.Password()
	u.User = nil
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, u.String(), strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	if hasPw {
		req.SetBasicAuth("git", pw)
	}
	req.Header.Set("Content-Type", "application/x-git-receive-pack-request")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST %s: %s\n%s", u, resp.Status, b)
	}
	return string(b)
}
