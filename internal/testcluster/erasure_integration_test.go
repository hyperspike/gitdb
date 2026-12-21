//go:build integration

package testcluster

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/hyperspike/gitdb/internal/keys"
	"github.com/hyperspike/gitdb/internal/node"
	"github.com/hyperspike/gitdb/internal/store"
	"github.com/hyperspike/gitdb/internal/transport"
)

// M4.B5, tenant erasure (design §11.10): the org's repos close the moment erasure is asked
// for; the reconciler then deletes every replica, deletes the pool only the org used and
// drops the org from the pool it shares with another org's fork, deletes its bundles and
// rows, destroys its KEK, and records each step. The other org's fork keeps working, the
// cluster's invariants hold, and backups never re-create the KEK.
func TestOrgErasure(t *testing.T) {
	c := New(t, Options{Nodes: 3, Routers: 1, Reconciler: true, Backups: true,
		Env: append([]string{"GITDB_PRUNE_GRACE=1s"}, reconcilerEnv...)})
	root, err := store.Bootstrap(tctx(t), c.DB.DSN("gitdb_migrator"), "root", 24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	admin := newCLI(t, c.GitURL(0), root)
	admin.ok("org", "create", "acme")
	admin.ok("org", "create", "beta")
	admin.ok("repo", "create", "acme/api")
	admin.ok("repo", "create", "acme/lib")
	admin.ok("user", "create", "dev")
	admin.ok("grant", "add", "acme", "--principal", "dev", "--role", "admin")
	admin.ok("grant", "add", "beta", "--principal", "dev", "--role", "admin")
	tok, _ := admin.token("--for", "dev", "--expires", "7d")
	dev := newCLI(t, c.GitURL(0), tok)

	g := newGitClient(t)
	src := t.TempDir()
	g.run(src, "init", "-q")
	g.commit(src, "f", "1")
	g.run(src, "push", "-q", c.RepoURL(0, "acme/api", tok), "main")
	g.run(src, "push", "-q", c.RepoURL(0, "acme/lib", tok), "main")
	tip := g.run(src, "rev-parse", "HEAD")
	dev.ok("repo", "fork", "acme/api", "--to", "beta")       // a pool shared with beta
	dev.ok("repo", "fork", "acme/lib", "--name", "lib-fork") // a pool only acme uses
	var acme int64
	if err := c.DB.Super.QueryRow(tctx(t), `SELECT id FROM orgs WHERE name = 'acme'`).Scan(&acme); err != nil {
		t.Fatal(err)
	}
	acmeRepos := []transport.RepoID{c.pathID(t, "acme/api"), c.pathID(t, "acme/lib"), c.pathID(t, "acme/lib-fork")}
	betaFork := c.pathID(t, "beta/api")
	shared := int64(c.count(t, `SELECT pool_id FROM repos WHERE path = 'beta/api'`))
	private := int64(c.count(t, `SELECT pool_id FROM repos WHERE path = 'acme/lib-fork'`))
	nodes := c.replicaNodes(t, "acme/api")
	tick(t, c, time.Minute, "backups of both orgs", func() bool {
		return c.count(t, `SELECT count(DISTINCT repo_id) FROM backups WHERE org_id = $1`, acme) == 3 &&
			c.count(t, `SELECT count(*) FROM backups WHERE repo_id = $1`, int64(betaFork)) > 0
	})
	if _, err := c.OrgKEKs().For(tctx(t), acme, false); err != nil {
		t.Fatalf("acme has no KEK before erasure: %v", err)
	}

	mig, err := store.Open(tctx(t), c.DB.DSN("gitdb_migrator"))
	if err != nil {
		t.Fatal(err)
	}
	defer mig.Close()
	if _, err := store.RequestOrgErasure(tctx(t), mig, "acme", "test"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.RequestOrgErasure(tctx(t), mig, "acme", "test"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("second request: %v", err)
	}
	for _, q := range []string{
		`SELECT count(*) FROM org_members WHERE org_id = $1`,
		`SELECT count(*) FROM grants WHERE org_id = $1 OR repo_id IN (SELECT id FROM repos WHERE org_id = $1)`,
		`SELECT count(*) FROM teams WHERE org_id = $1`,
	} {
		if n := c.count(t, q, acme); n != 0 {
			t.Errorf("%s = %d after the request", q, n)
		}
	}
	// Closed at once: nothing of acme is served, before any reconciler pass.
	if out, err := g.try(src, "ls-remote", c.RepoURL(0, "acme/api", tok)); err == nil {
		t.Fatalf("acme/api still served after the erasure request:\n%s", out)
	}

	tick(t, c, time.Minute, "the erasure to complete", func() bool {
		return c.count(t, `SELECT count(*) FROM org_erasures WHERE org_id = $1 AND completed_at IS NOT NULL`, acme) == 1
	})
	r, err := store.OrgErasure(tctx(t), mig, fmt.Sprint(acme))
	if err != nil {
		t.Fatal(err)
	}
	for name, at := range map[string]*time.Time{"repos": r.ReposClosed, "replicas": r.ReplicasPurged, "pools": r.PoolsReleased,
		"backups": r.BackupsDropped, "kek": r.KEKDestroyed, "completed": r.Completed} {
		if at == nil {
			t.Errorf("step %s has no completion time", name)
		}
	}

	// Live systems: no replica, no repo directory, no private pool; the shared pool lost
	// acme's refs and kept beta's.
	if n := c.count(t, `SELECT count(*) FROM replicas WHERE repo_id IN (SELECT id FROM repos WHERE org_id = $1)`, acme); n != 0 {
		t.Errorf("%d replicas rows left", n)
	}
	if n := c.count(t, `SELECT count(*) FROM pool_replicas WHERE pool_id = $1`, private); n != 0 {
		t.Errorf("%d pool_replicas rows of the private pool left", n)
	}
	for _, n := range nodes {
		dir := c.DataDir(transport.NodeID(n))
		for _, repo := range acmeRepos {
			if _, err := os.Stat(node.RepoPath(dir, repo)); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("%s: repo %d still on disk: %v", n, repo, err)
			}
		}
		if _, err := os.Stat(node.PoolPath(dir, private)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s: private pool %d still on disk: %v", n, private, err)
		}
		refs := g.run(node.PoolPath(dir, shared), "for-each-ref", "--format=%(refname)")
		if strings.Contains(refs, fmt.Sprintf("refs/members/%d/", acmeRepos[0])) ||
			!strings.Contains(refs, fmt.Sprintf("refs/members/%d/", betaFork)) {
			t.Errorf("%s: shared pool refs after erasure:\n%s", n, refs)
		}
	}
	clone := t.TempDir()
	g.run(clone, "clone", "-q", c.RepoURL(0, "beta/api", tok), ".")
	if got := g.run(clone, "rev-parse", "HEAD"); got != tip {
		t.Fatalf("beta's fork HEAD %s, want %s", got, tip)
	}
	c.Check(t)

	// Backups: no bundle or row of acme's, beta's untouched, and the KEK is gone for good.
	for _, repo := range acmeRepos {
		if keys, err := c.Objects().List(tctx(t), fmt.Sprintf("repos/%d/", repo)); err != nil || len(keys) != 0 {
			t.Errorf("repo %d: %d objects left in the bucket, %v", repo, len(keys), err)
		}
	}
	if n := c.count(t, `SELECT count(*) FROM backups WHERE org_id = $1`, acme); n != 0 {
		t.Errorf("%d backups rows left", n)
	}
	if n := c.count(t, `SELECT count(*) FROM backups WHERE repo_id = $1`, int64(betaFork)); n == 0 {
		t.Error("beta's backups went too")
	}
	if n := c.count(t, `SELECT count(*) FROM org_keks WHERE org_id = $1 AND destroyed_at IS NOT NULL`, acme); n != 1 {
		t.Error("org_keks.destroyed_at not set")
	}
	for range 3 {
		c.Clock().Advance(time.Hour)
		time.Sleep(100 * time.Millisecond)
	}
	if _, err := c.OrgKEKs().For(tctx(t), acme, false); !errors.Is(err, keys.ErrNoKEK) {
		t.Fatalf("acme's KEK after erasure: %v", err)
	}
	// The name goes last; the audit log has both ends.
	if n := c.count(t, `SELECT count(*) FROM orgs WHERE id = $1 AND name = 'erased-org-' || id AND erased_at IS NOT NULL`, acme); n != 1 {
		t.Error("org not renamed")
	}
	if n := c.count(t, `SELECT count(*) FROM audit_log WHERE org_id = $1 AND action IN ('org.erase_requested', 'org.erased')`, acme); n != 2 {
		t.Errorf("%d erasure audit rows, want 2", n)
	}
}

// M6.D1: a deleted repo is kept whole for delete_grace. Restored within it, it comes back
// under its id with its history, and takes pushes. Deleted again and left past the grace, its
// bytes leave every node (the row stays for audit) and it can't be restored. A delete with
// --now skips the grace.
func TestDeleteGrace(t *testing.T) {
	c := New(t, Options{Nodes: 3, Routers: 1, Reconciler: true, Env: append([]string{"GITDB_DELETE_GRACE=2h"}, reconcilerEnv...)})
	g, u, src := pushSetup(t, c)
	g.run(src, "push", "-q", u, "main")
	repo := repoID(t, c)
	id := fmt.Sprint(int64(repo))
	nodes := c.Nodes()
	held := func() bool {
		for _, n := range nodes {
			if _, err := os.Stat(node.RepoPath(c.DataDir(n), repo)); err != nil {
				return false
			}
		}
		return c.count(t, `SELECT count(*) FROM replicas WHERE repo_id = $1`, int64(repo)) == len(nodes)
	}
	purged := func() bool {
		for _, n := range nodes {
			if _, err := os.Stat(node.RepoPath(c.DataDir(n), repo)); !errors.Is(err, os.ErrNotExist) {
				return false
			}
		}
		return c.count(t, `SELECT count(*) FROM replicas WHERE repo_id = $1`, int64(repo)) == 0
	}
	ann := newCLI(t, c.GitURL(0), c.Token("ann", "acme", "admin"))
	pending := func(state string, want float64) func() bool {
		return func() bool { return c.ReconcilerMetric(0, `gitdb_repos_deleted_pending{state="`+state+`"}`) == want }
	}

	// Deleted, then an hour on: still whole, listed as restorable, and gone from git.
	ann.ok("repo", "delete", "acme/api")
	for range 6 {
		c.Clock().Advance(10 * time.Minute)
		time.Sleep(100 * time.Millisecond)
	}
	if !held() {
		t.Fatal("the deleted repo was purged inside the grace")
	}
	tick(t, c, time.Second, "the grace gauge", pending("grace", 1))
	if out := ann.ok("repo", "deleted", "acme"); !strings.Contains(out, `"path": "acme/api"`) || !strings.Contains(out, `"restorable": true`) {
		t.Fatalf("deleted repos: %s", out)
	}
	if out, err := g.try(t.TempDir(), "ls-remote", u); err == nil {
		t.Fatalf("a deleted repo answers: %q", out)
	}

	// Restored: same id, same history, and pushes work.
	newCLI(t, c.GitURL(0), c.Token("bob", "acme", "write")).fails("org admin", "repo", "restore", "acme", id)
	if out := ann.ok("repo", "restore", "acme", id); !strings.Contains(out, `"path": "acme/api"`) || !strings.Contains(out, `"id": `+id) {
		t.Fatalf("restore: %s", out)
	}
	g.commit(src, "a", "2")
	g.run(src, "push", "-q", u, "main")
	ann.fails("no deleted repo", "repo", "restore", "acme", id)
	tick(t, c, time.Second, "the grace gauge to clear", pending("grace", 0))

	// Deleted again; past the grace it's purged, and a restore is refused.
	ann.ok("repo", "delete", "acme/api")
	tick(t, c, 10*time.Minute, "the deleted repo's replicas to be purged", purged)
	ann.fails("being purged", "repo", "restore", "acme", id)
	if out := ann.ok("repo", "deleted", "acme"); !strings.Contains(out, `"restorable": false`) {
		t.Fatalf("deleted repos after the purge: %s", out)
	}
	if n := c.count(t, `SELECT count(*) FROM repos WHERE id = $1`, int64(repo)); n != 1 {
		t.Error("the repo row went too")
	}
	tick(t, c, time.Second, "the purging gauge to clear", func() bool { return pending("purging", 0)() && pending("grace", 0)() })

	// --now: purged on the next pass, with no clock to wait out.
	c.Seed("acme/web", false)
	g.run(src, "push", "-q", c.RepoURL(0, "acme/web", c.Token("alice", "acme", "write")), "main")
	var web int64
	if err := c.DB.Super.QueryRow(tctx(t), `SELECT id FROM repos WHERE path = 'acme/web'`).Scan(&web); err != nil {
		t.Fatal(err)
	}
	ann.ok("repo", "delete", "acme/web", "--now")
	tick(t, c, time.Second, "the repo deleted --now to be purged", func() bool {
		return c.count(t, `SELECT count(*) FROM replicas WHERE repo_id = $1`, web) == 0
	})
	ann.fails("being purged", "repo", "restore", "acme", fmt.Sprint(web))
	c.Check(t)
}
