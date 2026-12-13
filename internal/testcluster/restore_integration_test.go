//go:build integration

package testcluster

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hyperspike/gitdb/internal/node"
	"github.com/hyperspike/gitdb/internal/store"
	"github.com/hyperspike/gitdb/internal/transport"
)

// M4.B2: restore and restore tests. A bad force-push (main rewound to an unrelated commit, a
// tag deleted) and a branch created after the backup; restoring without --prune-newer-refs
// is refused, with it the backup's refs come back as a forward push (F24: the generation
// moves on, recorded under system:restore). The daily restore test verifies the backup. Then
// crypto-shred: with acme's KEK destroyed nothing of acme's restores, and another org's
// restore still works.
func TestRestore(t *testing.T) {
	c := New(t, Options{Nodes: 3, Routers: 1, Reconciler: true, Backups: true, Env: reconcilerEnv})
	rs := store.ReconcilerStore{Pool: c.DB.Super}
	g, u, src := pushSetup(t, c)
	g.run(src, "push", "-q", u, "main")
	g.run(src, "tag", "v1")
	g.run(src, "push", "-q", u, "v1")
	head := g.run(src, "rev-parse", "HEAD")
	acme, err := rs.FindRepo(tctx(t), "acme/api")
	if err != nil {
		t.Fatal(err)
	}
	backedUp := func(repo transport.RepoID, gen int) func() bool {
		return func() bool {
			return c.count(t, `SELECT count(*) FROM backups WHERE repo_id = $1 AND generation = $2`, int64(repo), gen) == 1
		}
	}
	tick(t, c, time.Minute, "the backup", backedUp(acme, 2))

	// The bad force-push, and a new branch.
	g.run(src, "checkout", "-q", "--orphan", "oops")
	g.commit(src, "x", "unrelated")
	g.run(src, "push", "-q", "--force", u, "oops:main")
	g.run(src, "push", "-q", u, ":refs/tags/v1")
	g.run(src, "push", "-q", u, "oops:refs/heads/feature")

	wait := func(id int64) store.RestoreStatus {
		t.Helper()
		var st store.RestoreStatus
		tick(t, c, 5*time.Second, "the restore job", func() bool {
			var err error
			st, err = rs.RestoreJobStatus(tctx(t), id)
			if err != nil {
				t.Fatal(err)
			}
			return st.State == "done" || st.State == "failed"
		})
		return st
	}
	p, err := rs.PlanRestore(tctx(t), acme, 0, false)
	if err != nil {
		t.Fatal(err)
	}
	if p.BackupGeneration != 2 || len(p.Newer) != 1 || p.Newer[0] != "refs/heads/feature" || len(p.Changes) != 2 {
		t.Fatalf("plan: %+v", p)
	}
	// Without prune, the reconciler refuses too (the admin tool refuses first).
	id, err := rs.RequestRestore(tctx(t), p, false, false, "test")
	if err != nil {
		t.Fatal(err)
	}
	if st := wait(id); st.State != "failed" || !strings.Contains(st.Error, "created after the backup") {
		t.Fatalf("restore without prune: %+v", st)
	}
	p, err = rs.PlanRestore(tctx(t), acme, 2, true)
	if err != nil {
		t.Fatal(err)
	}
	if id, err = rs.RequestRestore(tctx(t), p, true, false, "test"); err != nil {
		t.Fatal(err)
	}
	if _, err := rs.RequestRestore(tctx(t), p, true, false, "test"); !errors.Is(err, store.ErrRestorePending) {
		t.Fatalf("a second restore while one is pending: %v", err)
	}
	st := wait(id)
	if st.State != "done" || st.Generation != 6 {
		t.Fatalf("restore: %+v", st)
	}
	var method string
	var principal int64
	if err := c.DB.Super.QueryRow(tctx(t), `SELECT auth_method, principal_id FROM ref_log WHERE repo_id = $1 AND generation = 6`,
		int64(acme)).Scan(&method, &principal); err != nil || method != "restore" || principal != store.RestorePrincipal {
		t.Fatalf("ref_log of the restore: %s %d %v", method, principal, err)
	}
	if n := c.count(t, `SELECT count(*) FROM audit_log WHERE action = 'repo.restore'`); n != 1 {
		t.Fatalf("%d restore audit rows", n)
	}
	// Clients see the backup's refs, through the normal read path.
	dst := filepath.Join(t.TempDir(), "r")
	g.run(t.TempDir(), "clone", "-q", u, dst)
	if got := g.run(dst, "ls-remote", "origin"); !strings.Contains(got, head+"\trefs/heads/main") ||
		!strings.Contains(got, head+"\trefs/tags/v1") || strings.Contains(got, "feature") {
		t.Fatalf("refs after the restore:\n%s", got)
	}
	g.run(dst, "fsck", "--strict")
	c.Check(t)

	// The restore test verifies the latest backup (the restore's own, once it is taken).
	tick(t, c, 10*time.Minute, "a verified backup", func() bool {
		return c.count(t, `SELECT count(*) FROM backups WHERE repo_id = $1 AND verified_at IS NOT NULL`, int64(acme)) >= 1
	})

	// Another org's repo, backed up, then changed.
	beta := c.Seed("beta/lib", false)
	bu := c.RepoURL(0, "beta/lib", c.Token("bob", "beta", "write"))
	bsrc := t.TempDir()
	g.run(bsrc, "init", "-q")
	b1 := g.commit(bsrc, "b", "1")
	g.run(bsrc, "push", "-q", bu, "main")
	tick(t, c, 10*time.Minute, "beta's backup", backedUp(beta, 1))
	g.commit(bsrc, "b", "2")
	g.run(bsrc, "push", "-q", bu, "main")

	// Crypto-shred acme: its KEK is gone, so no DEK of its bundles unwraps.
	var acmeOrg int64
	if err := c.DB.Super.QueryRow(tctx(t), `SELECT org_id FROM repos WHERE id = $1`, int64(acme)).Scan(&acmeOrg); err != nil {
		t.Fatal(err)
	}
	if err := c.OrgKEKs().Destroy(tctx(t), acmeOrg); err != nil {
		t.Fatal(err)
	}
	g.run(src, "push", "-q", "--force", u, "oops:main")
	p, err = rs.PlanRestore(tctx(t), acme, 2, true)
	if err != nil {
		t.Fatal(err)
	}
	if id, err = rs.RequestRestore(tctx(t), p, true, false, "test"); err != nil {
		t.Fatal(err)
	}
	if st := wait(id); st.State != "failed" || !strings.Contains(st.Error, "KEK") {
		t.Fatalf("restore after the KEK was destroyed: %+v", st)
	}
	// Nothing in the bucket decrypts: every acme bundle's DEK is wrapped by the destroyed key.
	if _, err := c.OrgKEKs().For(tctx(t), acmeOrg, false); err == nil {
		t.Fatal("acme's KEK still exists")
	}

	p, err = rs.PlanRestore(tctx(t), beta, 1, false)
	if err != nil {
		t.Fatal(err)
	}
	if id, err = rs.RequestRestore(tctx(t), p, false, false, "test"); err != nil {
		t.Fatal(err)
	}
	if st := wait(id); st.State != "done" {
		t.Fatalf("beta's restore after acme's shred: %+v", st)
	}
	if got := strings.Fields(g.run(bsrc, "ls-remote", bu, "refs/heads/main"))[0]; got != b1 {
		t.Fatalf("beta main %s, want %s", got, b1)
	}
}

// M4.G1 (design §9.2): every replica of a repo is lost. The backup chain is rebuilt into
// fresh repos on the replicas and committed as a forward generation naming every ref of the
// backup; the push made after the backup is lost, and the branch it created is pruned.
// Clients then clone the backup's refs, and the invariant checker is clean.
func TestRestoreRebuild(t *testing.T) {
	c := New(t, Options{Nodes: 3, Routers: 1, Reconciler: true, Backups: true, Env: reconcilerEnv})
	rs := store.ReconcilerStore{Pool: c.DB.Super}
	g, u, src := pushSetup(t, c)
	g.run(src, "push", "-q", u, "main")
	g.run(src, "tag", "v1")
	g.run(src, "push", "-q", u, "v1")
	head := g.run(src, "rev-parse", "HEAD")
	repo, err := rs.FindRepo(tctx(t), "acme/api")
	if err != nil {
		t.Fatal(err)
	}
	tick(t, c, time.Minute, "the backup", func() bool {
		return c.count(t, `SELECT count(*) FROM backups WHERE repo_id = $1 AND generation = 2`, int64(repo)) == 1
	})
	// A push after the backup, then every replica lost.
	g.commit(src, "b", "2")
	g.run(src, "push", "-q", u, "main", "main:refs/heads/late")
	for _, id := range c.Nodes() {
		if err := os.RemoveAll(node.RepoPath(c.DataDir(id), repo)); err != nil {
			t.Fatal(err)
		}
	}
	// Each node's replica check stamps its replica lost, and the reconciler's status loop
	// counts the repo: alert GitDBRepoReplicasLost.
	tick(t, c, 15*time.Second, "the repo counted lost", func() bool {
		return c.ReconcilerMetric(0, "gitdb_repos_lost") == 1
	})
	if n := c.count(t, `SELECT count(*) FROM replicas WHERE repo_id = $1 AND lost_at IS NOT NULL`, int64(repo)); n != 3 {
		t.Fatalf("%d replicas stamped lost, want 3", n)
	}

	p, err := rs.PlanRestore(tctx(t), repo, 0, true)
	if err != nil {
		t.Fatal(err)
	}
	if p.BackupGeneration != 2 || len(p.Newer) != 1 || p.Newer[0] != "refs/heads/late" {
		t.Fatalf("plan: %+v", p)
	}
	id, err := rs.RequestRestore(tctx(t), p, true, true, "test")
	if err != nil {
		t.Fatal(err)
	}
	var st store.RestoreStatus
	tick(t, c, 5*time.Second, "the rebuild", func() bool {
		if st, err = rs.RestoreJobStatus(tctx(t), id); err != nil {
			t.Fatal(err)
		}
		return st.State == "done" || st.State == "failed"
	})
	if st.State != "done" || st.Generation != 4 {
		t.Fatalf("rebuild: %+v", st)
	}
	if n := c.count(t, `SELECT count(*) FROM replicas WHERE repo_id = $1 AND lost_at IS NOT NULL`, int64(repo)); n != 0 {
		t.Fatalf("%d replicas still stamped lost after the rebuild", n)
	}
	tick(t, c, 15*time.Second, "the lost count cleared", func() bool { return c.ReconcilerMetric(0, "gitdb_repos_lost") == 0 })
	tick(t, c, time.Second, "every replica at the rebuild's generation", func() bool {
		return c.count(t, `SELECT count(*) FROM replicas WHERE repo_id = $1 AND applied_generation = 4`, int64(repo)) == 3
	})
	dst := filepath.Join(t.TempDir(), "r")
	g.run(t.TempDir(), "clone", "-q", u, dst)
	if got := g.run(dst, "ls-remote", "origin"); !strings.Contains(got, head+"\trefs/heads/main") ||
		!strings.Contains(got, head+"\trefs/tags/v1") || strings.Contains(got, "late") {
		t.Fatalf("refs after the rebuild:\n%s", got)
	}
	g.run(dst, "fsck", "--strict")
	// Writable again.
	g.run(src, "fetch", "-q", u, "main")
	g.run(src, "reset", "-q", "--hard", "FETCH_HEAD")
	g.commit(src, "c", "3")
	g.run(src, "push", "-q", u, "main")
	c.Check(t)
}
