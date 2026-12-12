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

// A deleted repo's bytes leave every node: admin_delete_repo keeps the row for audit, and
// the purge-deleted loop removes the replicas' data, then their rows.
func TestPurgeDeletedRepo(t *testing.T) {
	c := New(t, Options{Nodes: 3, Routers: 1, Reconciler: true, Env: reconcilerEnv})
	g, u, src := pushSetup(t, c)
	g.run(src, "push", "-q", u, "main")
	repo := repoID(t, c)
	nodes := c.Nodes()
	for _, id := range nodes {
		if _, err := os.Stat(node.RepoPath(c.DataDir(id), repo)); err != nil {
			t.Fatalf("%s has no replica before the delete: %v", id, err)
		}
	}
	if _, err := c.DB.Super.Exec(tctx(t), `UPDATE repos SET deleted_at = now(), path = path || '.deleted-' || id WHERE id = $1`, int64(repo)); err != nil {
		t.Fatal(err)
	}
	tick(t, c, time.Minute, "the deleted repo's replicas to be purged", func() bool {
		return c.count(t, `SELECT count(*) FROM replicas WHERE repo_id = $1`, int64(repo)) == 0
	})
	for _, id := range nodes {
		if _, err := os.Stat(node.RepoPath(c.DataDir(id), repo)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s still holds the deleted repo: %v", id, err)
		}
	}
	if n := c.count(t, `SELECT count(*) FROM repos WHERE id = $1`, int64(repo)); n != 1 {
		t.Error("the repo row went too")
	}
	c.Check(t)
}
