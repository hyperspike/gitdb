//go:build integration

package testcluster

import (
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/hyperspike/gitdb/internal/invariant"
	"github.com/hyperspike/gitdb/internal/pitr"
)

// M4.B3: after a point-in-time recovery of PostgreSQL the replicas hold refs from the lost
// history, which the invariant checker reports (I2). pitr.Find names them, pitr.Resync moves
// the repo forward one generation, the heal loop converges every replica to PostgreSQL's refs,
// and the checker is clean again. The generation never goes back after the recovery.
func TestPITRResync(t *testing.T) {
	c := New(t, Options{Nodes: 3, Routers: 1, Reconciler: true, Env: reconcilerEnv})
	g, u, src := pushSetup(t, c)
	g.run(src, "push", "-q", u, "main")
	head1 := g.run(src, "rev-parse", "HEAD")
	repo := repoID(t, c)
	// The recovery point: PostgreSQL's state at generation 1.
	type ref struct {
		name   string
		target []byte
	}
	rows, err := c.DB.Super.Query(tctx(t), `SELECT name, target FROM refs WHERE repo_id = $1`, int64(repo))
	if err != nil {
		t.Fatal(err)
	}
	at1, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (ref, error) {
		var x ref
		return x, r.Scan(&x.name, &x.target)
	})
	if err != nil {
		t.Fatal(err)
	}
	// The history the recovery loses: main moves on, a branch appears.
	g.commit(src, "a", "2")
	g.run(src, "push", "-q", u, "main", "main:refs/heads/lost")
	g.commit(src, "a", "3")
	g.run(src, "push", "-q", u, "main")
	eventually(t, "every replica to apply", func() bool {
		return c.count(t, `SELECT count(*) FROM replicas WHERE repo_id = $1 AND applied_generation <> 3`, int64(repo)) == 0
	})

	// The recovery, as PostgreSQL sees it: everything after generation 1 never happened,
	// including the replicas' progress and the test's record of it.
	tx, err := c.DB.Super.Begin(tctx(t))
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`DELETE FROM ref_log WHERE repo_id = $1 AND generation > 1`,
		`DELETE FROM txns WHERE repo_id = $1 AND (commit_generation > 1 OR base_generation >= 1)`,
		`DELETE FROM secret_scan_queue WHERE repo_id = $1 AND generation > 1`,
		`DELETE FROM refs WHERE repo_id = $1`,
		`UPDATE repos SET generation = 1 WHERE id = $1`,
		`UPDATE replicas SET applied_generation = 1 WHERE repo_id = $1`,
		`DELETE FROM gitdb_test.replica_history WHERE repo_id = $1 AND (from_gen > 1 OR to_gen > 1)`,
	} {
		if _, err := tx.Exec(tctx(t), q, int64(repo)); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	for _, r := range at1 {
		if _, err := tx.Exec(tctx(t), `INSERT INTO refs (repo_id, org_id, name, target) SELECT id, org_id, $2, $3 FROM repos WHERE id = $1`,
			int64(repo), r.name, r.target); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(tctx(t)); err != nil {
		t.Fatal(err)
	}

	report, err := c.CheckReport(tctx(t), true)
	if err != nil {
		t.Fatal(err)
	}
	if n := countCheck(report, "I2-local-refs"); n != 3 {
		t.Fatalf("after the recovery the checker reports %d I2 violations, want 3:\n%s", n, report)
	}
	rep, err := pitr.Find(tctx(t), c.DB.Super, mustNodes(t, c), 0)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Checked != 3 || len(rep.Diverged) != 1 || len(rep.Diverged[0].Nodes) != 3 ||
		strings.Join(rep.Diverged[0].Refs, ",") != "refs/heads/lost,refs/heads/main" {
		t.Fatalf("find: %+v", rep)
	}
	gen, err := pitr.Resync(tctx(t), c.DB.Super, rep.Diverged[0])
	if err != nil || gen != 2 {
		t.Fatalf("resync: generation %d, %v", gen, err)
	}
	tick(t, c, time.Second, "the replicas to heal to generation 2", func() bool {
		return c.count(t, `SELECT count(*) FROM replicas WHERE repo_id = $1 AND applied_generation = 2`, int64(repo)) == 3
	})
	if report, err = c.CheckReport(tctx(t), true); err != nil || !report.OK() {
		t.Fatalf("after the resync: %s, %v", report, err)
	}
	if rep, err = pitr.Find(tctx(t), c.DB.Super, mustNodes(t, c), 0); err != nil || len(rep.Diverged) != 0 {
		t.Fatalf("find after the resync: %+v, %v", rep, err)
	}
	if got := g.run(src, "ls-remote", u); got != head1+"\tHEAD\n"+head1+"\trefs/heads/main" && got != head1+"\trefs/heads/main" {
		t.Fatalf("refs served after the resync:\n%s", got)
	}
	// Pushing goes on from PostgreSQL's history.
	g.run(src, "fetch", "-q", u, "main")
	g.run(src, "reset", "-q", "--hard", "FETCH_HEAD")
	g.commit(src, "a", "after")
	g.run(src, "push", "-q", u, "main")
	if n := c.count(t, `SELECT generation FROM repos WHERE id = $1`, int64(repo)); n != 3 {
		t.Fatalf("generation %d after the next push", n)
	}
}

func countCheck(r invariant.Report, check string) int {
	n := 0
	for _, v := range r.Violations {
		if v.Check == check {
			n++
		}
	}
	return n
}

func mustNodes(t *testing.T, c *Cluster) invariant.Nodes {
	t.Helper()
	git := newGitClient(t).git
	return invariant.Remote{Nodes: clusterClients{c}, Git: git, Scratch: t.TempDir()}
}
