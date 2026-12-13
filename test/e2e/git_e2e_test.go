//go:build e2e

package e2e

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/hyperspike/gitdb/internal/gitexec"
)

// gitc runs the git CLI on PATH (whatever version the container has) as a client.
type gitc struct {
	t   *testing.T
	e   *env
	git *gitexec.Runner
}

func newGit(t *testing.T, e *env) *gitc {
	t.Helper()
	r, err := gitexec.New(context.Background(), gitexec.Options{Home: t.TempDir(), Client: true})
	if err != nil {
		t.Fatal(err)
	}
	v := r.Version()
	t.Logf("git client %d.%d.%d", v[0], v[1], v[2])
	return &gitc{t: t, e: e, git: r}
}

func (g *gitc) try(dir string, args ...string) (string, error) {
	g.t.Helper()
	return g.tryWithin(30*time.Minute, dir, args...)
}

// tryWithin is try with a deadline of d.
func (g *gitc) tryWithin(d time.Duration, dir string, args ...string) (string, error) {
	g.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), d)
	defer cancel()
	var out strings.Builder
	full := append([]string{"-c", "http.sslCAInfo=" + g.e.CA, "-c", "core.askPass=", "-c", "credential.helper=",
		"-c", "user.name=e2e", "-c", "user.email=e2e@example.com", "-c", "init.defaultBranch=main",
		"-c", "core.hooksPath=/dev/null", "-c", "http.postBuffer=1048576"}, args...)
	if g.e.SSH != nil {
		full = append([]string{"-c", "core.sshCommand=ssh -F " + g.e.SSH.Config}, full...)
	}
	err := g.git.Run(ctx, gitexec.Cmd{Dir: dir, Args: full, Stdout: &out, Stderr: &out})
	return out.String(), err
}

func (g *gitc) run(dir string, args ...string) string {
	g.t.Helper()
	out, err := g.try(dir, args...)
	if err != nil {
		g.t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(out)
}

func (g *gitc) fail(dir string, args ...string) string {
	g.t.Helper()
	out, err := g.try(dir, args...)
	if err == nil {
		g.t.Fatalf("git %s succeeded, want a failure\n%s", strings.Join(args, " "), out)
	}
	return out
}

func write(t *testing.T, dir, name, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

// commit writes files in the worktree and commits everything.
func (g *gitc) commit(dir string, files map[string]string, msg string) string {
	g.t.Helper()
	for n, b := range files {
		write(g.t, dir, n, b)
	}
	g.run(dir, "add", "-A")
	g.run(dir, "commit", "-q", "--allow-empty", "-m", msg)
	return g.run(dir, "rev-parse", "HEAD")
}

func (g *gitc) lsRemote(url string) map[string]string {
	g.t.Helper()
	refs := map[string]string{}
	for l := range strings.SplitSeq(g.run(".", "ls-remote", url), "\n") {
		if oid, name, ok := strings.Cut(l, "\t"); ok {
			refs[name] = oid
		}
	}
	return refs
}

func TestGit(t *testing.T) {
	e := setup(t)
	if !e.Clients["git"] {
		t.Skip("git not in GITDB_E2E_CLIENTS")
	}
	g := newGit(t, e)
	o := e.newOrg(t, "git")
	big := strings.Repeat("a line of text that compresses and deltas well\n", 4000)
	for _, tr := range e.Transports {
		t.Run(tr, func(t *testing.T) {
			gt := *g
			gt.t = t
			g := &gt

			for _, proto := range []string{"0", "2"} {
				t.Run("basic/v"+proto, func(t *testing.T) {
					g := *g
					g.t = t
					path := e.repo(t, o, tr+"-basic-v"+proto, false)
					w, r := e.url(tr, o, path, "writer"), e.url(tr, o, path, "reader")
					src := t.TempDir()
					g.run(src, "init", "-q")
					first := g.commit(src, map[string]string{"README": "hello\n", "big.txt": big}, "first")
					g.run(src, "push", "-q", w, "main")

					dst := t.TempDir()
					g.run(dst, "-c", "protocol.version="+proto, "clone", "-q", r, ".")
					if got := g.run(dst, "rev-parse", "HEAD"); got != first {
						t.Fatalf("clone HEAD %s, want %s", got, first)
					}
					second := g.commit(src, map[string]string{"big.txt": big + "one more line\n"}, "second")
					g.run(src, "push", "-q", w, "main")
					g.run(dst, "-c", "protocol.version="+proto, "fetch", "-q", "origin")
					if got := g.run(dst, "rev-parse", "origin/main"); got != second {
						t.Fatalf("fetched %s, want %s", got, second)
					}
					if refs := g.lsRemote(r); refs["refs/heads/main"] != second || refs["HEAD"] != second {
						t.Fatalf("ls-remote %v", refs)
					}
					g.run(dst, "fsck", "--strict")
				})
			}

			t.Run("branch and tag, atomic and not, one stale", func(t *testing.T) {
				g := *g
				g.t = t
				path := e.repo(t, o, tr+"-"+"multi", false)
				w := e.url(tr, o, path, "writer")
				a := t.TempDir()
				g.run(a, "init", "-q")
				g.commit(a, map[string]string{"f": "1\n"}, "one")
				g.run(a, "push", "-q", w, "main", "main:dev")
				g.run(a, "fetch", "-q", w, "+refs/heads/*:refs/remotes/origin/*")
				lease := g.run(a, "rev-parse", "refs/remotes/origin/dev")

				// Someone else moves dev, so a's lease on it is stale.
				b := t.TempDir()
				g.run(b, "clone", "-q", w, ".")
				g.run(b, "checkout", "-q", "dev")
				moved := g.commit(b, map[string]string{"g": "2\n"}, "theirs")
				g.run(b, "push", "-q", "origin", "dev")

				feature := g.commit(a, map[string]string{"h": "3\n"}, "feature")
				g.run(a, "tag", "-a", "-m", "v1", "v1")
				specs := []string{"--force-with-lease=refs/heads/dev:" + lease, "HEAD:refs/heads/feature", "refs/tags/v1", "HEAD:refs/heads/dev"}

				out := g.fail(a, append([]string{"push", "--porcelain", "--atomic", w}, specs...)...)
				refs := g.lsRemote(w)
				if _, ok := refs["refs/heads/feature"]; ok || refs["refs/heads/dev"] != moved {
					t.Fatalf("atomic push with a stale lease changed refs: %v\n%s", refs, out)
				}
				out = g.fail(a, append([]string{"push", "--porcelain", w}, specs...)...)
				refs = g.lsRemote(w)
				if refs["refs/heads/feature"] != feature || refs["refs/tags/v1"] == "" || refs["refs/heads/dev"] != moved {
					t.Fatalf("non-atomic push: %v\n%s", refs, out)
				}
				if !strings.Contains(out, "stale info") {
					t.Errorf("no stale-info rejection for dev:\n%s", out)
				}
			})

			t.Run("lease, options, quiet, delete", func(t *testing.T) {
				g := *g
				g.t = t
				path := e.repo(t, o, tr+"-"+"lease", false)
				w := e.url(tr, o, path, "writer")
				a := t.TempDir()
				g.run(a, "init", "-q")
				one := g.commit(a, map[string]string{"f": "1\n"}, "one")
				g.run(a, "push", "-q", w, "main", "main:topic")
				g.run(a, "commit", "-q", "--amend", "-m", "rewritten")
				rewritten := g.run(a, "rev-parse", "HEAD")
				g.run(a, "push", "-q", "--force-with-lease=refs/heads/main:"+one, w, "main")
				g.run(a, "commit", "-q", "--allow-empty", "-m", "opts")
				g.run(a, "push", "-q", "-o", "ci.skip", "-o", "reviewer=someone", w, "main")
				if out := g.run(a, "commit", "-q", "--allow-empty", "-m", "quiet"); out != "" {
					t.Fatal(out)
				}
				if out := g.run(a, "push", "--quiet", w, "main"); out != "" {
					t.Errorf("--quiet push printed:\n%s", out)
				}
				g.run(a, "push", "-q", w, ":topic")
				refs := g.lsRemote(w)
				if _, ok := refs["refs/heads/topic"]; ok || refs["refs/heads/main"] == rewritten {
					t.Fatalf("refs after lease/options/quiet/delete: %v", refs)
				}
				if refs["refs/heads/main"] != g.run(a, "rev-parse", "HEAD") {
					t.Fatalf("main %s, want local HEAD", refs["refs/heads/main"])
				}
			})

			t.Run("thin pack", func(t *testing.T) {
				g := *g
				g.t = t
				path := e.repo(t, o, tr+"-"+"thin", false)
				w := e.url(tr, o, path, "writer")
				a := t.TempDir()
				g.run(a, "init", "-q")
				g.commit(a, map[string]string{"big.txt": big}, "base")
				g.run(a, "push", "-q", w, "main")
				b := t.TempDir()
				g.run(b, "clone", "-q", w, ".")
				g.commit(b, map[string]string{"big.txt": big + "changed\n"}, "delta")
				// GIT_TRACE_PACKET would show it; the pack is small only if it's a delta against
				// the base blob the server has.
				out := g.run(b, "push", "--progress", "--thin", "origin", "main")
				if !strings.Contains(out, "Writing objects") {
					t.Logf("push output:\n%s", out)
				}
				c := t.TempDir()
				g.run(c, "clone", "-q", "--mirror", w, ".")
				g.run(c, "fsck", "--strict")
			})

			t.Run("large push", func(t *testing.T) {
				g := *g
				g.t = t
				path := e.repo(t, o, tr+"-"+"large", false)
				w := e.url(tr, o, path, "writer")
				a := t.TempDir()
				g.run(a, "init", "-q")
				const files = 16
				per := e.Large / files
				sums := map[string]string{}
				for i := range files {
					name := fmt.Sprintf("blob%02d.bin", i)
					sums[name] = randomFile(t, filepath.Join(a, name), per)
				}
				g.run(a, "add", "-A")
				g.run(a, "commit", "-q", "-m", "large")
				start := time.Now()
				out := g.run(a, "push", "--progress", w, "main")
				d := time.Since(start)
				t.Logf("pushed %d MiB in %v (%.1f MiB/s)", e.Large>>20, d.Round(time.Millisecond), float64(e.Large)/(1<<20)/d.Seconds())
				if !strings.Contains(out, "Writing objects: 100%") || !strings.Contains(out, "replicated") {
					t.Errorf("push progress missing:\n%s", out)
				}
				dst := t.TempDir()
				start = time.Now()
				g.run(dst, "clone", "-q", e.url(tr, o, path, "reader"), ".")
				d = time.Since(start)
				t.Logf("cloned %d MiB in %v (%.1f MiB/s)", e.Large>>20, d.Round(time.Millisecond), float64(e.Large)/(1<<20)/d.Seconds())
				for name, want := range sums {
					if got := fileSum(t, filepath.Join(dst, name)); got != want {
						t.Fatalf("%s: sha256 %s after clone, want %s", name, got, want)
					}
				}
			})

			t.Run("public_read", func(t *testing.T) {
				g := *g
				g.t = t
				path := e.repo(t, o, tr+"-"+"public", true)
				a := t.TempDir()
				g.run(a, "init", "-q")
				head := g.commit(a, map[string]string{"f": "public\n"}, "public")
				g.run(a, "push", "-q", e.url(tr, o, path, "writer"), "main")

				if tr == "ssh" { // SSH has no anonymous access: the reader clones instead
					dst := t.TempDir()
					g.run(dst, "clone", "-q", e.url(tr, o, path, "reader"), ".")
					if got := g.run(dst, "rev-parse", "HEAD"); got != head {
						t.Fatalf("clone HEAD %s, want %s", got, head)
					}
					return
				}
				anon := e.url(tr, o, path, "")
				dst := t.TempDir()
				g.run(dst, "clone", "-q", anon, ".")
				if got := g.run(dst, "rev-parse", "HEAD"); got != head {
					t.Fatalf("anonymous clone HEAD %s, want %s", got, head)
				}
				g.commit(dst, map[string]string{"f": "anon\n"}, "anon")
				out := g.fail(dst, "push", "origin", "main")
				if !strings.Contains(out, "Authentication failed") && !strings.Contains(out, "401") && !strings.Contains(out, "could not read Username") {
					t.Errorf("anonymous push didn't fail on authentication:\n%s", out)
				}
				req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, anon+"/info/refs?service=git-receive-pack", nil)
				resp, err := e.http.Do(req)
				if err != nil {
					t.Fatal(err)
				}
				_, _ = io.Copy(io.Discard, resp.Body)
				_ = resp.Body.Close()
				if resp.StatusCode != http.StatusUnauthorized {
					t.Errorf("anonymous receive-pack advertisement: %s, want 401", resp.Status)
				}
				if refs := g.lsRemote(anon); !slices.Contains([]string{head}, refs["refs/heads/main"]) {
					t.Errorf("anonymous ls-remote: %v", refs)
				}
			})
		})
	}
}

// randomFile writes n random bytes to path and returns their sha256.
func randomFile(t *testing.T, path string, n int64) string {
	t.Helper()
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	h := sha256.New()
	if _, err := io.CopyN(io.MultiWriter(f, h), rand.Reader, n); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(h.Sum(nil))
}

func fileSum(t *testing.T, path string) string {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(h.Sum(nil))
}
