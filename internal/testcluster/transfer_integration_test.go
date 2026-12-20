//go:build integration && failpoints

package testcluster

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hyperspike/gitdb/internal/store"
	"github.com/hyperspike/gitdb/internal/transport"
)

// M5.M1: moving a repo between orgs takes two approvals. An admin of acme offers acme/api to
// beta, which freezes it (no pushes, renames or restores); beta declining, or the offer
// expiring, unfreezes it. An admin of acme can't accept on beta's behalf. Once an admin of
// beta accepts, the reconciler re-wraps the repo's backups under beta's KEK and moves it with
// its history: beta's people push to beta/core, acme's lose it, and with acme's KEK destroyed
// the backups taken in acme still restore. Erasing an org drops the transfers it is part of.
func TestRepoTransfer(t *testing.T) {
	c := New(t, Options{Nodes: 3, Routers: 1, Reconciler: true, Backups: true, Env: reconcilerEnv})
	rs := store.ReconcilerStore{Pool: c.DB.Super}
	c.Seed("acme/api", false)
	c.Seed("beta/other", false)
	alice := c.Token("alice", "acme", "write")
	ann := newCLI(t, c.GitURL(0), c.Token("ann", "acme", "admin"))
	ben := newCLI(t, c.GitURL(0), c.Token("ben", "beta", "admin"))
	bob := c.Token("bob", "beta", "write")
	acmeURL, betaURL := c.RepoURL(0, "acme/api", alice), c.RepoURL(0, "beta/core", bob)

	g := newGitClient(t)
	src := t.TempDir()
	g.run(src, "init", "-q")
	g.commit(src, "a", "1")
	g.run(src, "push", "-q", acmeURL, "main")
	repo, err := rs.FindRepo(tctx(t), "acme/api")
	if err != nil {
		t.Fatal(err)
	}
	backedUp := func(gen int) func() bool {
		return func() bool {
			return c.count(t, `SELECT count(*) FROM backups WHERE repo_id = $1 AND generation = $2`, int64(repo), gen) == 1
		}
	}
	tick(t, c, time.Minute, "the first backup", backedUp(1))
	head2 := g.commit(src, "a", "2")
	g.run(src, "push", "-q", acmeURL, "main")
	tick(t, c, time.Minute, "the second backup", backedUp(2))
	var acmeOrg, betaOrg int64
	if err := c.DB.Super.QueryRow(tctx(t), `SELECT (SELECT id FROM orgs WHERE name = 'acme'), (SELECT id FROM orgs WHERE name = 'beta')`).
		Scan(&acmeOrg, &betaOrg); err != nil {
		t.Fatal(err)
	}
	id := fmt.Sprint(int64(repo))
	frozen := func() {
		t.Helper()
		g.commit(src, "a", "frozen")
		wantIn(t, g.pushFails(src, acmeURL, "main"), "read-only")
		g.run(src, "reset", "-q", "--hard", "HEAD~1")
		ann.fails("being transferred", "repo", "rename", "acme/api", "other")
	}

	// Offered, frozen, and declined by beta: acme pushes again.
	ann.ok("repo", "transfer", "acme/api", "beta/core")
	frozen()
	if p, err := rs.PlanRestore(tctx(t), repo, 2, false); err != nil {
		t.Fatal(err)
	} else if _, err := rs.RequestRestore(tctx(t), p, false, false, "test"); err == nil || !strings.Contains(err.Error(), "being transferred") {
		t.Fatalf("a restore during the transfer: %v", err)
	}
	if out := ben.ok("transfer", "list", "beta"); !strings.Contains(out, `"from_path": "acme/api"`) || !strings.Contains(out, `"to_path": "beta/core"`) {
		t.Fatalf("beta's transfers: %s", out)
	}
	ann.fails("no transfer", "transfer", "accept", "acme", id)
	ann.fails("receiving org", "transfer", "accept", "beta", id)
	ben.ok("transfer", "cancel", "beta", id)
	g.commit(src, "a", "thawed")
	g.run(src, "push", "-q", acmeURL, "main")
	g.run(src, "push", "-q", "--force", acmeURL, head2+":refs/heads/main")
	g.run(src, "reset", "-q", "--hard", head2)

	// Offered again, left to expire.
	ann.ok("repo", "transfer", "acme/api", "beta/core", "--expires", "1h")
	frozen()
	tick(t, c, 10*time.Minute, "the offer to expire", func() bool {
		return c.count(t, `SELECT count(*) FROM repo_transfers`) == 0
	})
	ben.fails("no transfer", "transfer", "accept", "beta", id)
	g.commit(src, "a", "thawed again")
	g.run(src, "push", "-q", acmeURL, "main")
	g.run(src, "push", "-q", "--force", acmeURL, head2+":refs/heads/main")
	g.run(src, "reset", "-q", "--hard", head2)
	history := c.count(t, `SELECT count(*) FROM ref_log WHERE repo_id = $1`, int64(repo))

	// Offered, accepted by beta, moved by the reconciler.
	ann.ok("repo", "transfer", "acme/api", "beta/core")
	ben.ok("transfer", "accept", "beta", id)
	tick(t, c, 10*time.Second, "the move", func() bool {
		return c.count(t, `SELECT count(*) FROM repos WHERE id = $1 AND org_id = $2 AND path = 'beta/core' AND NOT read_only`,
			int64(repo), betaOrg) == 1
	})
	for _, q := range []string{
		`SELECT count(*) FROM refs WHERE repo_id = $1 AND org_id <> $2`,
		`SELECT count(*) FROM ref_log WHERE repo_id = $1 AND org_id <> $2`,
		`SELECT count(*) FROM txns WHERE repo_id = $1 AND org_id <> $2`,
		`SELECT count(*) FROM backups WHERE repo_id = $1 AND (org_id <> $2 OR aad_org_id IS DISTINCT FROM ` + fmt.Sprint(acmeOrg) + `)`,
		`SELECT count(*) FROM backup_jobs WHERE repo_id = $1 AND org_id <> $2`,
		`SELECT count(*) FROM repo_transfers WHERE repo_id = $1 AND $2 > 0`,
	} {
		if n := c.count(t, q, int64(repo), betaOrg); n != 0 {
			t.Fatalf("%s: %d rows", q, n)
		}
	}
	if n := c.count(t, `SELECT count(*) FROM ref_log WHERE repo_id = $1`, int64(repo)); n != history {
		t.Fatalf("%d ref_log rows after the move, want the %d before it", n, history)
	}
	if n := c.count(t, `SELECT count(*) FROM audit_log WHERE action = 'repo.transfer.finish'`); n != 2 {
		t.Fatalf("%d finish audit rows, want one per org", n)
	}

	// beta's people have it; acme's don't, under either name.
	if out := g.run(t.TempDir(), "ls-remote", betaURL, "refs/heads/main"); !strings.Contains(out, head2) {
		t.Fatalf("beta/core main: %q", out)
	}
	g.pushFails(src, c.RepoURL(0, "beta/core", alice), "main")
	if out, err := g.try(t.TempDir(), "ls-remote", acmeURL); err == nil {
		t.Fatalf("acme/api still answers: %q", out)
	}
	head3 := g.commit(src, "a", "3")
	g.run(src, "push", "-q", betaURL, "main")
	tick(t, c, time.Minute, "a backup under beta", func() bool {
		return c.count(t, `SELECT count(*) FROM backups WHERE repo_id = $1 AND org_id = $2 AND aad_org_id IS NULL`,
			int64(repo), betaOrg) >= 1
	})

	// acme's KEK goes; the backups taken in acme restore with beta's.
	if err := c.OrgKEKs().Destroy(tctx(t), acmeOrg); err != nil {
		t.Fatal(err)
	}
	g.run(src, "push", "-q", "--force", betaURL, head2+":refs/heads/main")
	p, err := rs.PlanRestore(tctx(t), repo, transport.Generation(2), false)
	if err != nil {
		t.Fatal(err)
	}
	rid, err := rs.RequestRestore(tctx(t), p, false, false, "test")
	if err != nil {
		t.Fatal(err)
	}
	var st store.RestoreStatus
	tick(t, c, 5*time.Second, "the restore", func() bool {
		if st, err = rs.RestoreJobStatus(tctx(t), rid); err != nil {
			t.Fatal(err)
		}
		return st.State == "done" || st.State == "failed"
	})
	if st.State != "done" {
		t.Fatalf("restoring a backup taken in acme, after acme's KEK was destroyed: %+v", st)
	}
	if out := g.run(t.TempDir(), "ls-remote", betaURL, "refs/heads/main"); !strings.Contains(out, head2) || strings.Contains(out, head3) {
		t.Fatalf("beta/core main after the restore: %q", out)
	}
	// Erasing the receiving org (break-glass) drops a pending transfer and unfreezes the repo.
	c.Seed("gamma/x", false)
	ben.ok("repo", "transfer", "beta/core", "gamma/core")
	mig, err := store.Open(tctx(t), c.DB.DSN("gitdb_migrator"))
	if err != nil {
		t.Fatal(err)
	}
	defer mig.Close()
	if _, err := store.RequestOrgErasure(tctx(t), mig, "gamma", "test"); err != nil {
		t.Fatal(err)
	}
	if n := c.count(t, `SELECT count(*) FROM repo_transfers`); n != 0 {
		t.Fatalf("%d transfers after gamma's erasure", n)
	}
	g.run(src, "push", "-q", betaURL, "main")

	dst := filepath.Join(t.TempDir(), "r")
	g.run(t.TempDir(), "clone", "-q", betaURL, dst)
	g.run(dst, "fsck", "--strict")
	c.Check(t)
}
