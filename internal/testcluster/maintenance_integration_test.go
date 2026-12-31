//go:build integration

package testcluster

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/hyperspike/gitdb/internal/certs"
	"github.com/hyperspike/gitdb/internal/failpoint"
	"github.com/hyperspike/gitdb/internal/node"
	"github.com/hyperspike/gitdb/internal/transport"
)

// M3.M1: the per-node triggers write the multi-pack index after writes; the reconciler's
// weekly cruft repack and prune visits every current replica, one replica of a repo at a
// time, and drops objects unreachable for longer than prune_grace.
func TestMaintenance(t *testing.T) {
	c := New(t, Options{Nodes: 3, Routers: 1, Reconciler: true, Env: []string{"GITDB_PRUNE_GRACE=1s"}})
	g, u, src := pushSetup(t, c)
	g.run(src, "push", "-q", u, "main")
	g.run(src, "checkout", "-q", "-b", "tmp")
	gone := g.commit(src, "tmp", "x")
	g.run(src, "push", "-q", u, "tmp")
	g.run(src, "push", "-q", u, ":tmp")
	g.run(src, "checkout", "-q", "main")
	g.commit(src, "b", "2")
	g.run(src, "push", "-q", u, "main")
	repo := repoID(t, c)

	has := func(id transport.NodeID, oid string) bool {
		_, err := g.try(node.RepoPath(c.DataDir(id), repo), "cat-file", "-e", oid)
		return err == nil
	}
	eventually(t, "every replica to write its multi-pack index", func() bool {
		c.Clock().Advance(time.Minute)
		for _, id := range c.Nodes() {
			if _, err := os.Stat(filepath.Join(node.RepoPath(c.DataDir(id), repo), "objects", "pack", "multi-pack-index")); err != nil {
				return false
			}
		}
		return true
	})
	for _, id := range c.Nodes() {
		if !has(id, gone) {
			t.Fatalf("%s lost %s before any prune", id, gone)
		}
	}

	// More than 15 packs (each push promotes one) and the next pass repacks geometrically.
	packs := func(id transport.NodeID) int {
		m, _ := filepath.Glob(filepath.Join(node.RepoPath(c.DataDir(id), repo), "objects", "pack", "*.pack"))
		return len(m)
	}
	for i := range 16 {
		g.commit(src, "n", string(rune('a'+i)))
		g.run(src, "push", "-q", u, "main")
	}
	if n := packs("n1"); n <= 15 {
		t.Fatalf("n1 has %d packs after 16 pushes, want more than 15", n)
	}
	eventually(t, "the pack count to trigger a geometric repack", func() bool {
		c.Clock().Advance(time.Minute)
		for _, id := range c.Nodes() {
			if packs(id) > 8 {
				return false
			}
		}
		return true
	})

	kept := g.run(src, "rev-parse", "HEAD")
	time.Sleep(1100 * time.Millisecond) // past prune_grace
	if _, err := c.DB.Super.Exec(tctx(t), `UPDATE replicas SET maintained_at = now() - interval '8 days'`); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the weekly maintenance to visit every replica", func() bool {
		c.Clock().Advance(time.Minute)
		var due, leased int
		if err := c.DB.Super.QueryRow(tctx(t), `SELECT count(*) FILTER (WHERE maintained_at < now() - interval '1 day'),
			count(*) FILTER (WHERE maint_started_at IS NOT NULL) FROM replicas`).Scan(&due, &leased); err != nil {
			t.Fatal(err)
		}
		if leased > 1 {
			t.Fatalf("%d replicas of one repo maintained at once", leased)
		}
		return due == 0
	})
	for _, id := range c.Nodes() {
		if has(id, gone) {
			t.Errorf("%s still has %s, unreachable for longer than prune_grace", id, gone)
		}
		if !has(id, kept) {
			t.Errorf("%s lost %s, which main reaches", id, kept)
		}
	}
	// Each node recorded its replica's size for space moves (migration 0024).
	var sized int
	if err := c.DB.Super.QueryRow(tctx(t), `SELECT count(*) FROM replicas WHERE bytes > 0`).Scan(&sized); err != nil {
		t.Fatal(err)
	}
	if sized != len(c.Nodes()) {
		t.Errorf("%d replicas have a size after weekly maintenance, want %d", sized, len(c.Nodes()))
	}
	if n := c.ReconcilerMetric(0, `gitdb_maintenance_runs_total{result="ok"}`); n < 3 {
		t.Errorf("gitdb_maintenance_runs_total = %v, want 3", n)
	}
	c.Check(t)
}

// I5: a lagging replica holds promoted packs its refs don't reach, so it never prunes; the
// reconciler skips it and a direct request is refused until it catches up.
func TestPruneGuard(t *testing.T) {
	// heal_after is measured by Postgres's now(), not the fake clock: at the 10s default the
	// heal lands right at eventually's 10s deadline.
	c := New(t, Options{Nodes: 3, Routers: 1, Reconciler: true, Env: reconcilerEnv})
	g, u, src := pushSetup(t, c)
	g.run(src, "push", "-q", u, "main")
	repo := repoID(t, c)
	c.Failpoints(rule(t, "n3", failpoint.NodeApplyBeforeCAS, "error(lag)"))
	g.commit(src, "b", "2")
	g.run(src, "push", "-q", u, "main")
	if a, gen := applied(t, c, "n3"), generation(t, c); a >= gen {
		t.Fatalf("n3 at %d of %d: not lagging", a, gen)
	}
	err := c.ClientAs(certs.RoleReconciler, "n3").RunMaintenance(tctx(t), repo, transport.MaintPrune, 0)
	if !errors.Is(err, transport.ErrConflict) {
		t.Fatalf("prune on a lagging replica: %v, want ErrConflict", err)
	}
	c.Failpoints(rule(t, "n3", failpoint.NodeApplyBeforeCAS, "off"))
	eventually(t, "n3 to catch up", func() bool {
		c.Clock().Advance(time.Minute)
		return applied(t, c, "n3") == generation(t, c)
	})
	if err := c.ClientAs(certs.RoleReconciler, "n3").RunMaintenance(tctx(t), repo, transport.MaintPrune, 0); err != nil {
		t.Fatalf("prune on a current replica: %v", err)
	}
	c.Check(t)
}

// F15: the weekly prune races a push. The push's objects are in its quarantine, its Promote
// waits for the repo lock the prune holds, and whatever the repack found unreachable is
// younger than prune_grace, so nothing the push needs is deleted.
func TestF15PruneRacesPush(t *testing.T) {
	c := New(t, Options{Nodes: 3, Routers: 1})
	g, u, src := pushSetup(t, c)
	g.run(src, "push", "-q", u, "main")
	repo := repoID(t, c)
	allApplied := func() bool {
		for _, id := range c.Nodes() {
			if applied(t, c, id) != generation(t, c) {
				return false
			}
		}
		return true
	}
	eventually(t, "every replica to apply the first push", allApplied) // else the guard refuses
	c.Failpoints(rule(t, "n1", failpoint.NodeMaintBeforePrune, "delay(2s)"))
	done := make(chan error, 1)
	rc := c.ClientAs(certs.RoleReconciler, "n1")
	go func() { done <- rc.RunMaintenance(tctx(t), repo, transport.MaintPrune, 0) }()
	time.Sleep(500 * time.Millisecond) // into the delay, holding the repo lock
	for i := range 3 {
		g.commit(src, "c", string(rune('a'+i)))
		g.run(src, "push", "-q", u, "main")
	}
	if err := <-done; err != nil {
		t.Fatalf("maintenance: %v", err)
	}
	c.Failpoints(rule(t, "n1", failpoint.NodeMaintBeforePrune, "off"))
	eventually(t, "every replica to apply the pushes", allApplied)
	c.Check(t)
}
