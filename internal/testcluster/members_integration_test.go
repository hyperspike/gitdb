//go:build integration

package testcluster

import (
	"strings"
	"testing"
	"time"

	"github.com/hyperspike/gitdb/internal/store"
)

// Users belong to orgs (design §11.1): a personal org with every user, membership through
// grants, teams or an admin, and leaving takes the org's grants along.
func TestOrgMembership(t *testing.T) {
	c := New(t, Options{Nodes: 3, Routers: 1})
	root, err := store.Bootstrap(tctx(t), c.DB.DSN("gitdb_migrator"), "root", 24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	admin := newCLI(t, c.GitURL(0), root)
	if out := admin.ok("org", "member", "list", "root"); !strings.Contains(out, `"personal"`) {
		t.Fatalf("root's personal org:\n%s", out)
	}
	admin.ok("org", "create", "acme")
	admin.ok("user", "create", "alice")
	admin.ok("user", "create", "bob")
	admin.fails("409", "user", "create", "acme") // users and orgs share the namespace
	admin.fails("409", "org", "create", "alice")

	// alice administers her own org: repos there are hers to create and push.
	alice, _ := admin.token("--for", "alice", "--expires", "7d")
	ac := newCLI(t, c.GitURL(0), alice)
	ac.ok("repo", "create", "alice/dotfiles")
	g := newGitClient(t)
	src := t.TempDir()
	g.run(src, "init", "-q")
	g.commit(src, "a", "1")
	g.run(src, "push", "-q", c.RepoURL(0, "alice/dotfiles", alice), "main")
	ac.fails("400", "org", "member", "add", "alice", "bob") // a personal org has one member
	ac.fails("400", "org", "leave", "alice")
	ac.fails("403", "org", "member", "list", "acme")

	// An org grant makes alice a member; an admin adds bob, who gets no access by it.
	admin.ok("grant", "add", "acme", "--principal", "alice", "--role", "write")
	admin.ok("repo", "create", "acme/api")
	admin.ok("org", "member", "add", "acme", "bob")
	out := ac.ok("org", "member", "list", "acme")
	if !strings.Contains(out, `"alice"`) || !strings.Contains(out, `"grant"`) || !strings.Contains(out, `"bob"`) || !strings.Contains(out, `"manual"`) {
		t.Fatalf("acme members:\n%s", out)
	}
	bob, _ := admin.token("--for", "bob", "--expires", "7d")
	if o, err := g.try(t.TempDir(), "ls-remote", c.RepoURL(0, "acme/api", bob)); err == nil {
		t.Fatalf("membership alone gave access:\n%s", o)
	}
	if o := ac.ok("org", "list"); !strings.Contains(o, "acme") || !strings.Contains(o, "alice") {
		t.Fatalf("alice's orgs:\n%s", o)
	}

	// bob leaves on his own; removing alice takes her org grant.
	newCLI(t, c.GitURL(0), bob).ok("org", "leave", "acme")
	g.run(t.TempDir(), "ls-remote", c.RepoURL(0, "acme/api", alice))
	admin.ok("org", "member", "remove", "acme", "alice")
	c.Clock().Advance(2 * time.Minute)
	if o, err := g.try(t.TempDir(), "ls-remote", c.RepoURL(0, "acme/api", alice)); err == nil {
		t.Fatalf("removed member keeps access:\n%s", o)
	}
	if o := admin.ok("org", "member", "list", "acme"); strings.Contains(o, "alice") || strings.Contains(o, "bob") {
		t.Fatalf("acme members after leaving:\n%s", o)
	}
}
