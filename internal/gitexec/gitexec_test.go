package gitexec

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func runner(t *testing.T) *Runner {
	t.Helper()
	r, err := New(context.Background(), Options{Home: t.TempDir()})
	if err != nil {
		t.Skipf("no usable git: %v", err)
	}
	return r
}

func out(t *testing.T, r *Runner, dir string, stdin string, args ...string) string {
	t.Helper()
	c := Cmd{Dir: dir, Args: args}
	if stdin != "" {
		c.Stdin = strings.NewReader(stdin)
	}
	b, err := r.Output(context.Background(), c)
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(b))
}

func TestVersion(t *testing.T) {
	v, err := parseVersion("git version 2.54.0 (Apple Git-157)\n")
	if err != nil || v != [3]int{2, 54, 0} {
		t.Fatalf("%v %v", v, err)
	}
	if !less([3]int{2, 44, 9}, MinVersion) || less([3]int{2, 45, 0}, MinVersion) {
		t.Fatal("less")
	}
	if r := runner(t); less(r.Version(), MinVersion) {
		t.Fatal("New accepted an old git")
	}
}

// M1.N1 done-when: repo config asking for weak durability loses to the pinned values.
func TestFsyncPinned(t *testing.T) {
	r := runner(t)
	ctx := context.Background()
	repo := filepath.Join(t.TempDir(), "r.git")
	if err := r.Init(ctx, repo, "sha1"); err != nil {
		t.Fatal(err)
	}
	for k, v := range map[string]string{"core.fsyncMethod": "writeout-only", "core.fsync": "none"} {
		if err := r.ConfigSet(ctx, repo, k, v); err != nil {
			t.Fatal(err)
		}
	}
	for key, want := range map[string]string{"core.fsync": "all", "core.fsyncMethod": "fsync"} {
		got, err := r.ConfigGet(ctx, repo, key, true)
		if err != nil || got != "command line:\t"+want {
			t.Errorf("%s = %q, %v; want command line: %s", key, got, err, want)
		}
	}
	for _, args := range [][]string{{"-c", "core.fsync=none", "status"}, {"-ccore.fsyncMethod=writeout-only", "status"}, {"--config-env=core.fsync=X", "status"}} {
		if err := r.Run(ctx, Cmd{Dir: repo, Args: args}); !errors.Is(err, ErrPinnedConfig) {
			t.Errorf("%v: %v", args, err)
		}
	}
	if err := r.Run(ctx, Cmd{Dir: repo, Args: []string{"-c", "core.bare=true", "rev-parse", "--git-dir"}}); err != nil {
		t.Errorf("other -c refused: %v", err)
	}
}

func TestEnvironment(t *testing.T) {
	r := runner(t)
	ctx := context.Background()
	if err := r.Run(ctx, Cmd{Args: []string{"version"}, Env: []string{"GIT_DIR=/etc"}}); err == nil {
		t.Fatal("caller set GIT_DIR")
	}
	t.Setenv("GIT_DIR", "/nonexistent") // the node's own environment never leaks in
	repo := filepath.Join(t.TempDir(), "r.git")
	if err := r.Init(ctx, repo, "sha1"); err != nil {
		t.Fatal(err)
	}
	if got := out(t, r, repo, "", "rev-parse", "--git-dir"); got != "." {
		t.Fatalf("git-dir = %q", got)
	}
}

// Cmd.Config reaches git through the environment, keeps the pinned config, and never shows
// in an Error (M6.X1).
func TestCmdConfig(t *testing.T) {
	r := runner(t)
	ctx := context.Background()
	repo := filepath.Join(t.TempDir(), "r.git")
	if err := r.Init(ctx, repo, "sha1"); err != nil {
		t.Fatal(err)
	}
	b, err := r.Output(ctx, Cmd{Dir: repo, Args: []string{"config", "--get", "http.extraheader"}, Config: [][2]string{{"http.extraHeader", "Authorization: Basic c2VjcmV0"}}})
	if err != nil || strings.TrimSpace(string(b)) != "Authorization: Basic c2VjcmV0" {
		t.Fatalf("http.extraheader = %q, %v", b, err)
	}
	if got, err := r.ConfigGet(ctx, repo, "core.fsync", false); err != nil || got != "all" {
		t.Fatalf("core.fsync = %q, %v", got, err)
	}
	err = r.Run(ctx, Cmd{Dir: repo, Args: []string{"no-such-command"}, Config: [][2]string{{"http.extraHeader", "Authorization: Basic c2VjcmV0"}}})
	if err == nil || strings.Contains(err.Error(), "c2VjcmV0") {
		t.Fatalf("the error shows the secret: %v", err)
	}
	if err := r.Run(ctx, Cmd{Dir: repo, Args: []string{"status"}, Config: [][2]string{{"core.fsync", "none"}}}); !errors.Is(err, ErrPinnedConfig) {
		t.Fatalf("Config overrode pinned config: %v", err)
	}
}

func TestTimeoutAndStderr(t *testing.T) {
	r := runner(t)
	pr, pw := io.Pipe() // never written: cat-file waits forever
	defer pw.Close()
	repo := filepath.Join(t.TempDir(), "r.git")
	if err := r.Init(context.Background(), repo, "sha1"); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	err := r.Run(context.Background(), Cmd{Dir: repo, Args: []string{"cat-file", "--batch"}, Stdin: pr, Timeout: 200 * time.Millisecond})
	if !errors.Is(err, context.DeadlineExceeded) || time.Since(start) > 3*time.Second {
		t.Fatalf("err = %v after %v", err, time.Since(start))
	}

	r.stderrLimit = 16
	err = r.Run(context.Background(), Cmd{Dir: repo, Args: []string{"rev-parse", "--verify", "no-such-ref-with-a-long-name"}})
	var ge *Error
	if !errors.As(err, &ge) || ge.ExitCode == 0 || !strings.HasSuffix(ge.Stderr, "[stderr truncated]") || len(ge.Stderr) > 16+20 {
		t.Fatalf("err = %#v", err)
	}
}

// The node's push path end to end: a thin pack from a client goes into a quarantine whose
// alternates are the repo's objects; the repo's objects/ is untouched until the pack is moved.
func TestQuarantineRoundTrip(t *testing.T) {
	r := runner(t)
	ctx := context.Background()
	dir := t.TempDir()
	src, repo := filepath.Join(dir, "src"), filepath.Join(dir, "repo.git")
	if err := r.Run(ctx, Cmd{Args: []string{"init", "-q", src}}); err != nil {
		t.Fatal(err)
	}
	if err := r.Init(ctx, repo, "sha1"); err != nil {
		t.Fatal(err)
	}
	commit := func(content, parent string) string {
		blob := out(t, r, src, content, "hash-object", "-w", "--stdin")
		tree := out(t, r, src, "100644 blob "+blob+"\tf.txt\n", "mktree")
		args := []string{"-c", "user.name=t", "-c", "user.email=t@e", "commit-tree", tree, "-m", content}
		if parent != "" {
			args = append(args, "-p", parent)
		}
		return out(t, r, src, "", args...)
	}
	big := strings.Repeat("line of text that deltas well\n", 2000)
	c1 := commit(big, "")
	c2 := commit(big+"one more line\n", c1)

	push := func(tip, base string) string {
		// A pack of tip, thin against base (what git push sends after a fetch).
		revs := tip + "\n"
		if base != "" {
			revs += "^" + base + "\n"
		}
		args := []string{"pack-objects", "--stdout", "--revs"}
		if base != "" {
			args = append(args, "--thin")
		}
		var pack bytes.Buffer
		if err := r.Run(ctx, Cmd{Dir: src, Args: args, Stdin: strings.NewReader(revs), Stdout: &pack}); err != nil {
			t.Fatal(err)
		}
		inc := filepath.Join(dir, "incoming", tip)
		if err := os.MkdirAll(filepath.Join(inc, "pack"), 0o750); err != nil {
			t.Fatal(err)
		}
		q := &Quarantine{Dir: inc, Alternates: []string{filepath.Join(repo, "objects")}}
		before := snapshot(t, filepath.Join(repo, "objects"))
		if _, err := r.IndexPack(ctx, repo, q, &pack, 1<<30); err != nil {
			t.Fatal(err)
		}
		if err := r.CheckConnectivity(ctx, repo, q, []string{tip}); err != nil {
			t.Fatalf("connectivity: %v", err)
		}
		if got := snapshot(t, filepath.Join(repo, "objects")); got != before {
			t.Fatal("index-pack wrote into the repo's objects")
		}
		if m, err := r.Missing(ctx, repo, nil, []string{tip}); err != nil || len(m) != 1 {
			t.Fatalf("tip visible before promote: %v %v", m, err)
		}
		// Promote: move pack files into the repo.
		files, _ := filepath.Glob(filepath.Join(inc, "pack", "*"))
		for _, f := range files {
			if err := os.Rename(f, filepath.Join(repo, "objects", "pack", filepath.Base(f))); err != nil {
				t.Fatal(err)
			}
		}
		return tip
	}
	zero := strings.Repeat("0", 40)
	push(c1, "")
	if err := r.UpdateRefs(ctx, repo, []RefUpdate{{Name: "refs/heads/main", New: c1}}, zero); err != nil {
		t.Fatal(err)
	}
	push(c2, c1) // thin: its delta base comes from the repo through the alternate
	if err := r.UpdateRefs(ctx, repo, []RefUpdate{{Name: "refs/heads/main", Old: c1, New: c2}, {Name: "refs/tags/v1", New: c1}}, zero); err != nil {
		t.Fatal(err)
	}
	// A stale old fails the whole transaction.
	if err := r.UpdateRefs(ctx, repo, []RefUpdate{{Name: "refs/tags/v2", New: c2}, {Name: "refs/heads/main", Old: c1, New: c1}}, zero); err == nil {
		t.Fatal("stale update succeeded")
	}
	refs, err := r.ForEachRef(ctx, repo)
	if err != nil || len(refs) != 2 || refs[0] != (Ref{"refs/heads/main", c2}) || refs[1] != (Ref{"refs/tags/v1", c1}) {
		t.Fatalf("refs = %v, %v", refs, err)
	}
	var adv bytes.Buffer
	if err := r.UploadPack(ctx, repo, "version=2", true, nil, &adv); err != nil || !strings.Contains(adv.String(), "version 2") {
		t.Fatalf("advertise: %q %v", adv.String(), err)
	}
	if err := r.UpdateRefs(ctx, repo, []RefUpdate{{Name: "refs/tags/v1", Old: c1}}, zero); err != nil {
		t.Fatal(err)
	}

	// A pack missing objects fails the connectivity check.
	inc := filepath.Join(dir, "incoming", "broken")
	_ = os.MkdirAll(filepath.Join(inc, "pack"), 0o750)
	q := &Quarantine{Dir: inc, Alternates: []string{filepath.Join(repo, "objects")}}
	c3 := commit("unrelated", "")
	var pack bytes.Buffer // only the commit object, without its tree
	if err := r.Run(ctx, Cmd{Dir: src, Args: []string{"pack-objects", "--stdout"}, Stdin: strings.NewReader(c3 + "\n"), Stdout: &pack}); err != nil {
		t.Fatal(err)
	}
	// --strict already refuses it; the connectivity check is the second line for objects
	// referenced only by the new tips.
	_, err = r.IndexPack(ctx, repo, q, &pack, 0)
	if err == nil {
		err = r.CheckConnectivity(ctx, repo, q, []string{c3})
	}
	if err == nil {
		t.Fatal("a pack without its tree was accepted")
	}
	// A tip the pack doesn't contain at all fails the connectivity check.
	if err := r.CheckConnectivity(ctx, repo, q, []string{strings.Repeat("ab", 20)}); err == nil {
		t.Fatal("connectivity passed a missing tip")
	}
}

func snapshot(t *testing.T, dir string) string {
	t.Helper()
	var b strings.Builder
	_ = filepath.Walk(dir, func(p string, fi os.FileInfo, err error) error {
		if err == nil {
			b.WriteString(p + " " + fi.ModTime().String() + "\n")
		}
		return nil
	})
	return b.String()
}

// git exits 0 without reading stdin, which never ends; ctx ends while the copier is still
// blocked reading it. Run must not report success, since the caller would then read stdin
// concurrently with the abandoned copier.
func TestRunAbandonedStdinIsAnError(t *testing.T) {
	r := runner(t)
	pr, pw := io.Pipe()
	defer func() { _ = pw.Close() }()
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	err := r.Run(ctx, Cmd{Dir: t.TempDir(), Args: []string{"version"}, Stdin: pr})
	if err == nil || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Run = %v, want an error carrying the deadline", err)
	}
}
