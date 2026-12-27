//go:build integration && failpoints

package testcluster

import (
	"fmt"
	"testing"
	"time"

	"github.com/hyperspike/gitdb/internal/store"
)

// Migration 0046: while gitdb is read-only, clones are served and pushes and the admin API's
// writes are refused with the reason; revoking a token still works. Off, pushes go through.
func TestInstanceReadOnly(t *testing.T) {
	c := New(t, Options{Nodes: 3, Routers: 1})
	root, err := store.Bootstrap(tctx(t), c.DB.DSN("gitdb_migrator"), "root", 24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	admin := newCLI(t, c.GitURL(0), root)
	admin.ok("org", "create", "acme")
	admin.ok("repo", "create", "acme/api")
	alice := c.Token("alice", "acme", "write")
	url := c.RepoURL(0, "acme/api", alice)
	g := newGitClient(t)
	src := t.TempDir()
	g.run(src, "init", "-q")
	g.commit(src, "a", "1")
	g.run(src, "push", "-q", url, "main")

	_, spare := admin.token("--for", "alice")
	if _, err := store.SetInstanceReadOnly(tctx(t), c.DB.Super, true, "upgrade to 0.43", "gitdb-admin", "ops", false); err != nil {
		t.Fatal(err)
	}
	time.Sleep(2500 * time.Millisecond) // the router's cache
	g.commit(src, "a", "2")
	wantIn(t, g.pushFails(src, url, "main"), "read-only for maintenance: upgrade to 0.43")
	g.run(t.TempDir(), "clone", "-q", url, "clone")
	admin.fails("read-only for maintenance", "repo", "create", "acme/other")
	admin.ok("token", "revoke", fmt.Sprint(spare))

	if _, err := store.SetInstanceReadOnly(tctx(t), c.DB.Super, false, "", "gitdb-admin", "ops", false); err != nil {
		t.Fatal(err)
	}
	time.Sleep(2500 * time.Millisecond)
	g.run(src, "push", "-q", url, "main")
	admin.ok("repo", "create", "acme/other")
}
