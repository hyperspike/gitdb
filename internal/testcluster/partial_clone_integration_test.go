//go:build integration && failpoints

package testcluster

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hyperspike/gitdb/internal/failpoint"
)

// Partial clone (Hagane's repo-mount design, B1): a blobless clone through the router,
// whose checkout and history fetch their blobs lazily by id, while an object a push left
// behind without a ref (F5) stays unfetchable. Only the cheap filters are offered.
func TestPartialClone(t *testing.T) {
	c := New(t, Options{Nodes: 3, Routers: 1, Reconciler: true, Env: sweepEnv})
	g, u, src := pushSetup(t, c)
	write := func(name, content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(src, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		g.run(src, "add", name)
	}
	write("f.txt", "first version\n")
	g.run(src, "commit", "-q", "-m", "one")
	old := g.run(src, "rev-parse", "HEAD:f.txt")
	write("f.txt", "second version\n")
	write("big.bin", strings.Repeat("0123456789abcdef", 4096))
	g.run(src, "commit", "-q", "-m", "two")
	g.run(src, "push", "-q", u, "main")

	write("secret.txt", "pushed, never committed\n")
	g.run(src, "commit", "-q", "-m", "secret")
	secret := g.run(src, "rev-parse", "HEAD:secret.txt")
	c.Failpoints(rule(t, "r1", failpoint.RouterAfterPromote, "crash"))
	crashedPush(t, c, g, src, u)
	tick(t, c, time.Second, "promoted txns aborted", func() bool {
		s := txnStates(t, c)
		return s["aborted"] >= 1 && s["promoted"] == 0
	})

	parent := t.TempDir()
	dst := filepath.Join(parent, "blobless")
	g.run(parent, "clone", "-q", "--filter=blob:none", "--no-checkout", u, dst)
	if missing := g.run(dst, "rev-list", "--objects", "--missing=print", "--all"); !strings.Contains(missing, "?") {
		t.Fatalf("a blobless clone has every blob:\n%s", missing)
	}
	g.run(dst, "checkout", "-q", "main")
	if b, err := os.ReadFile(filepath.Join(dst, "f.txt")); err != nil || string(b) != "second version\n" {
		t.Fatalf("f.txt after a lazy checkout = %q, %v", b, err)
	}
	if got := g.run(dst, "cat-file", "-p", old); got != "first version" {
		t.Fatalf("a blob from history = %q", got)
	}
	if out, err := g.try(dst, "cat-file", "-p", secret); err == nil {
		t.Fatalf("a partial clone fetched a blob no ref reaches:\n%s", out)
	}

	limited := filepath.Join(parent, "limited")
	g.run(parent, "clone", "-q", "--filter=blob:limit=1k", u, limited)
	if fi, err := os.Stat(filepath.Join(limited, "big.bin")); err != nil || fi.Size() != 64<<10 {
		t.Fatalf("big.bin in a blob:limit clone: %v, %v", fi, err)
	}
	g.run(parent, "clone", "-q", "--filter=tree:0", "--no-checkout", u, filepath.Join(parent, "treeless"))

	if out, err := g.try(parent, "clone", "-q", "--filter=sparse:oid=main:f.txt", "--no-checkout", u, filepath.Join(parent, "sparse")); err == nil {
		t.Fatalf("a sparse:oid filter was served:\n%s", out)
	} else if !strings.Contains(out, "filter") {
		t.Fatalf("sparse:oid refused without saying why:\n%s", out)
	}
}

// The same over SSH, where protocol v2 is split into stateless exchanges and protocol v0 is
// one upload-pack: a blobless clone and its lazy checkout.
func TestPartialCloneSSH(t *testing.T) {
	needSSH(t)
	c := New(t, Options{Nodes: 3, Routers: 1})
	c.Seed("acme/api", false)
	asAlice := newGitClient(t).ssh(c.SSHKey("alice", "acme", "write", ""))
	g := asAlice.g
	url := c.SSHURL(0, "acme/api")
	src := t.TempDir()
	g.run(src, "init", "-q")
	if err := os.WriteFile(filepath.Join(src, "f.txt"), []byte("over ssh\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	g.run(src, "add", "f.txt")
	g.run(src, "commit", "-q", "-m", "one")
	asAlice.run(src, "push", "-q", url, "main")

	parent := t.TempDir()
	dst := filepath.Join(parent, "v2")
	asAlice.run(parent, "clone", "-q", "--filter=blob:none", "--no-checkout", url, dst)
	asAlice.run(dst, "checkout", "-q", "main")
	if b, err := os.ReadFile(filepath.Join(dst, "f.txt")); err != nil || string(b) != "over ssh\n" {
		t.Fatalf("f.txt after a lazy checkout over SSH = %q, %v", b, err)
	}
	// Protocol v0 serves the filtered clone, but its upload-pack allows only tips as wants,
	// so a lazy fetch under v0 is refused; under v2, git's default, it works.
	v0 := filepath.Join(parent, "v0")
	asAlice.run(parent, "-c", "protocol.version=0", "clone", "-q", "--filter=blob:none", "--no-checkout", url, v0)
	if out, err := asAlice.try(v0, "-c", "protocol.version=0", "checkout", "-q", "main"); err == nil {
		t.Fatalf("a v0 lazy fetch by id was served:\n%s", out)
	}
	asAlice.run(v0, "checkout", "-q", "main")
}
