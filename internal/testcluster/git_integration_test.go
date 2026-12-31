//go:build integration

package testcluster

import (
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hyperspike/gitdb/internal/gitexec"
)

// gitClient runs the real git CLI against the cluster, never prompting for credentials.
type gitClient struct {
	t   *testing.T
	git *gitexec.Runner
}

func newGitClient(t *testing.T) *gitClient {
	g, err := gitexec.New(tctx(t), gitexec.Options{Home: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	return &gitClient{t: t, git: g}
}

// try runs git in dir and returns combined output and the error.
func (g *gitClient) try(dir string, args ...string) (string, error) {
	g.t.Helper()
	var out strings.Builder
	full := append([]string{"-c", "core.askPass=false", "-c", "credential.helper=", "-c", "user.name=t", "-c", "user.email=t@example.com",
		"-c", "init.defaultBranch=main", "-c", "protocol.version=2"}, args...)
	var stderr strings.Builder
	err := g.git.Run(tctx(g.t), gitexec.Cmd{Dir: dir, Args: full, Stdout: &out, Stderr: &stderr})
	if stderr.Len() > 0 && !strings.HasPrefix(args[0], "rev-parse") {
		out.WriteString(stderr.String())
	}
	return out.String(), err
}

func (g *gitClient) run(dir string, args ...string) string {
	g.t.Helper()
	out, err := g.try(dir, args...)
	if err != nil {
		g.t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(out)
}

func (g *gitClient) commit(dir, file, content string) string {
	g.t.Helper()
	// The message goes in a file: a single argument is limited to 128 KiB on Linux, and
	// some tests commit larger bodies.
	msg := filepath.Join(g.t.TempDir(), "msg")
	if err := os.WriteFile(msg, []byte(file+": "+content), 0o600); err != nil {
		g.t.Fatal(err)
	}
	g.run(dir, "-c", "core.hooksPath=/dev/null", "commit", "-q", "--allow-empty", "-F", msg)
	return g.run(dir, "rev-parse", "HEAD")
}

// The M1 happy path through the router with real git: push, clone, push again, fetch,
// delete a branch, and the rejections a client sees.
func TestGitPushClone(t *testing.T) {
	c := New(t, Options{Nodes: 3, Routers: 1})
	c.Seed("acme/api", false)
	alice := c.Token("alice", "acme", "write")
	reader := c.Token("rita", "acme", "read")
	outsider := c.Token("mallory", "", "")
	g := newGitClient(t)
	url := c.RepoURL(0, "acme/api", alice)

	src := t.TempDir()
	g.run(src, "init", "-q")
	first := g.commit(src, "a", "1")
	g.run(src, "push", "-q", url, "main", "main:refs/heads/dev")

	dst := t.TempDir()
	g.run(dst, "clone", "-q", c.RepoURL(0, "acme/api", reader), ".")
	if got := g.run(dst, "rev-parse", "HEAD"); got != first {
		t.Fatalf("clone HEAD = %s, want %s", got, first)
	}

	second := g.commit(src, "a", "2")
	g.run(src, "push", "-q", url, "main")
	g.run(dst, "pull", "-q", "--ff-only")
	if got := g.run(dst, "rev-parse", "HEAD"); got != second {
		t.Fatalf("after pull HEAD = %s, want %s", got, second)
	}

	// A push from a clone that is behind is told to fetch first.
	behind := t.TempDir()
	g.run(behind, "init", "-q")
	g.commit(behind, "b", "x")
	if out, err := g.try(behind, "push", url, "main"); err == nil || !strings.Contains(out, "fetch first") {
		t.Fatalf("stale push: err=%v\n%s", err, out)
	}

	// Readers can't push (403); outsiders see 404; anonymous gets a challenge.
	if out, err := g.try(src, "push", c.RepoURL(0, "acme/api", reader), "main:refs/heads/r"); err == nil || !strings.Contains(out, "403") {
		t.Fatalf("reader push: err=%v\n%s", err, out)
	}
	if out, err := g.try(t.TempDir(), "ls-remote", c.RepoURL(0, "acme/api", outsider)); err == nil || !strings.Contains(out, "not found") {
		t.Fatalf("outsider: err=%v\n%s", err, out)
	}
	if out, err := g.try(t.TempDir(), "ls-remote", c.RepoURL(0, "acme/api", "")); err == nil || !strings.Contains(out, "Authentication failed") && !strings.Contains(out, "could not read Username") {
		t.Fatalf("anonymous: err=%v\n%s", err, out)
	}

	// Delete a branch; deleting HEAD's branch is refused.
	g.run(src, "push", "-q", url, ":refs/heads/dev")
	if out, err := g.try(src, "push", url, ":refs/heads/main"); err == nil || !strings.Contains(out, "deletion of the current branch") {
		t.Fatalf("delete HEAD branch: err=%v\n%s", err, out)
	}

	// An atomic push with one stale ref commits nothing.
	g.commit(src, "a", "3")
	if out, err := g.try(src, "push", "--atomic", url, "main", first+":refs/heads/dev2", "HEAD~2:refs/heads/main2"); err != nil {
		t.Fatalf("atomic push: %v\n%s", err, out)
	}
	// The server's own atomic check: delete main2 (correct old) and dev2 (stale old) in one
	// atomic request. Nothing may change, and both commands report failure.
	main2 := g.run(src, "rev-parse", "HEAD~2")
	body := pkt(main2+" "+zero+" refs/heads/main2\x00report-status atomic delete-refs\n") +
		pkt(second+" "+zero+" refs/heads/dev2\n") + "0000"
	resp := rawPost(t, c.RepoURL(0, "acme/api", alice)+"/git-receive-pack", body)
	if !strings.Contains(resp, "ng refs/heads/main2") || !strings.Contains(resp, "ng refs/heads/dev2") {
		t.Fatalf("atomic stale response:\n%q", resp)
	}
	refs := g.run(t.TempDir(), "ls-remote", url)
	if strings.Contains(refs, "refs/heads/dev\n") {
		t.Fatalf("dev survived its delete:\n%s", refs)
	}
	if !strings.Contains(refs, "refs/heads/main2") || !strings.Contains(refs, "refs/heads/dev2") {
		t.Fatalf("missing refs:\n%s", refs)
	}

}

const zero = "0000000000000000000000000000000000000000"

func pkt(s string) string { return fmt.Sprintf("%04x%s", len(s)+4, s) }

// rawPost sends a receive-pack request body and returns the response.
func rawPost(t *testing.T, rawURL, body string) string {
	t.Helper()
	u, err := url.Parse(rawURL)
	if err != nil {
		t.Fatal(err)
	}
	pw, _ := u.User.Password()
	u.User = nil
	req, err := http.NewRequestWithContext(tctx(t), http.MethodPost, u.String(), strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.SetBasicAuth("git", pw)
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
