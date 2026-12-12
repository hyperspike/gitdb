//go:build integration && failpoints

package testcluster

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/hyperspike/gitdb/internal/failpoint"
	"github.com/hyperspike/gitdb/internal/node"
	"github.com/hyperspike/gitdb/internal/transport"
)

func applied(t *testing.T, c *Cluster, n transport.NodeID) int64 {
	t.Helper()
	var g int64
	if err := c.DB.Super.QueryRow(tctx(t), `SELECT applied_generation FROM replicas WHERE node_id = $1`, string(n)).Scan(&g); err != nil {
		t.Fatal(err)
	}
	return g
}

func generation(t *testing.T, c *Cluster) int64 {
	t.Helper()
	var g int64
	if err := c.DB.Super.QueryRow(tctx(t), `SELECT generation FROM repos`).Scan(&g); err != nil {
		t.Fatal(err)
	}
	return g
}

// tick advances the fake clock a step at a time, so the reconciler's and nodes' loops run,
// until cond holds or 15s of real time pass.
func tick(t *testing.T, c *Cluster, step time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		c.Clock().Advance(step)
		time.Sleep(50 * time.Millisecond)
	}
}

var reconcilerEnv = []string{"GITDB_HEAL_AFTER=200ms", "GITDB_HEARTBEAT_INTERVAL=1s"}

// M2.C2: a replica that missed a commit is healed from a sibling once it has been behind for
// heal_after.
func TestHealLaggingReplica(t *testing.T) {
	c := New(t, Options{Nodes: 3, Routers: 1, Reconciler: true, Env: reconcilerEnv})
	g, u, src := pushSetup(t, c)
	g.run(src, "push", "-q", u, "main")
	c.Failpoints(rule(t, "n3", failpoint.NodeControlRPC, "error"))
	g.commit(src, "b", "2")
	g.run(src, "push", "-q", u, "main")
	c.Failpoints(rule(t, "n3", failpoint.NodeControlRPC, "off"))
	if a, gen := applied(t, c, "n3"), generation(t, c); a >= gen {
		t.Fatalf("n3 at %d, repo at %d: the failpoint didn't leave it behind", a, gen)
	}
	tick(t, c, time.Second, "n3 healed", func() bool { return applied(t, c, "n3") == generation(t, c) })
}

// M2.C2: a commit whose Apply ran nowhere (the router stopped right after the CAS, F6/F7)
// leaves every replica behind and no sibling at the target. The promoted objects are on every
// replica, so each heals from its own disk.
func TestHealEveryReplicaBehind(t *testing.T) {
	c := New(t, Options{Nodes: 3, Routers: 1, Reconciler: true, Env: reconcilerEnv})
	g, u, src := pushSetup(t, c)
	g.run(src, "push", "-q", u, "main")
	c.Failpoints(rule(t, "r1", failpoint.RouterAfterCommit, "error"))
	g.commit(src, "b", "2")
	g.run(src, "push", "-q", u, "main")
	c.Failpoints(rule(t, "r1", failpoint.RouterAfterCommit, "off"))
	gen := generation(t, c)
	for _, n := range c.Nodes() {
		if applied(t, c, n) >= gen {
			t.Fatalf("%s already at %d", n, gen)
		}
	}
	tick(t, c, time.Second, "every replica healed", func() bool {
		for _, n := range c.Nodes() {
			if applied(t, c, n) != gen {
				return false
			}
		}
		return true
	})
}

// M2.C2 and the seeding path of M2.C3: a replica whose repo is gone from disk is rebuilt by
// Heal, which creates the repo and fetches every object from a sibling.
func TestHealRebuildsMissingRepo(t *testing.T) {
	c := New(t, Options{Nodes: 3, Routers: 1, Reconciler: true, Env: reconcilerEnv})
	g, u, src := pushSetup(t, c)
	g.run(src, "push", "-q", u, "main")
	c.Failpoints(rule(t, "n3", failpoint.NodeControlRPC, "error"))
	g.commit(src, "b", "2")
	g.run(src, "push", "-q", u, "main")
	c.Failpoints(rule(t, "n3", failpoint.NodeControlRPC, "off"))
	var repo int64
	if err := c.DB.Super.QueryRow(tctx(t), `SELECT id FROM repos`).Scan(&repo); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(node.RepoPath(c.DataDir("n3"), transport.RepoID(repo))); err != nil {
		t.Fatal(err)
	}
	tick(t, c, time.Second, "n3 rebuilt", func() bool { return applied(t, c, "n3") == generation(t, c) })
	// The cleanup's invariant check (I1, I2) compares n3's refs and objects with PG.
}

// M2.C4: txns stuck past txn_ttl are aborted, and each node deletes incoming/<txid> of every
// txn that isn't live, keeping live ones.
func TestSweep(t *testing.T) {
	c := New(t, Options{Nodes: 1, Routers: 1, Reconciler: true,
		Env: append(reconcilerEnv, "GITDB_TXN_TTL=1s", "GITDB_INCOMING_SWEEP_INTERVAL=1s")})
	c.Seed("acme/api", false)
	ctx := tctx(t)
	const stuck, live, unknown = "11111111111111111111111111111111", "22222222222222222222222222222222", "33333333333333333333333333333333"
	if _, err := c.DB.Super.Exec(ctx, `INSERT INTO txns (id, repo_id, org_id, router_id, state, base_generation, started_at)
		SELECT $1::uuid, id, org_id, 'r1', 'preparing', 0, now() - interval '1 hour' FROM repos`, stuck); err != nil {
		t.Fatal(err)
	}
	if _, err := c.DB.Super.Exec(ctx, `INSERT INTO txns (id, repo_id, org_id, router_id, state, base_generation)
		SELECT $1::uuid, id, org_id, 'r1', 'preparing', 0 FROM repos`, live); err != nil {
		t.Fatal(err)
	}
	incoming := filepath.Join(c.DataDir("n1"), "incoming")
	old := time.Now().Add(-time.Hour)
	for _, id := range []string{stuck, live, unknown} {
		d := filepath.Join(incoming, id)
		if err := os.MkdirAll(d, 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(d, old, old); err != nil {
			t.Fatal(err)
		}
	}
	gone := func(id string) bool {
		_, err := os.Stat(filepath.Join(incoming, id))
		return os.IsNotExist(err)
	}
	tick(t, c, time.Second, "stuck txn aborted and swept", func() bool {
		var st string
		_ = c.DB.Super.QueryRow(ctx, `SELECT state FROM txns WHERE id = $1::uuid`, stuck).Scan(&st)
		return st == "aborted" && gone(stuck) && gone(unknown)
	})
	if gone(live) {
		t.Fatal("the sweep deleted a live txn's incoming directory")
	}
	// Don't leave the live txn for the invariant check's stuck-txn rule.
	if _, err := c.DB.Super.Exec(ctx, `UPDATE txns SET state = 'aborted', finished_at = now() WHERE id = $1::uuid`, live); err != nil {
		t.Fatal(err)
	}
}

// M2.L1: a node whose heartbeat stops is marked dead after heartbeat_ttl + dead_after; the
// others are not.
func TestMarkDead(t *testing.T) {
	c := New(t, Options{Nodes: 3, Routers: 1, Reconciler: true,
		Env: append(reconcilerEnv, "GITDB_HEARTBEAT_TTL=1s", "GITDB_DEAD_AFTER=1s")})
	c.Kill("n3")
	state := func(n string) string {
		var s string
		if err := c.DB.Super.QueryRow(tctx(t), `SELECT state FROM nodes WHERE id = $1`, n).Scan(&s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	tick(t, c, time.Second, "n3 marked dead", func() bool { return state("n3") == "dead" })
	for _, n := range []string{"n1", "n2"} {
		if s := state(n); s != "active" {
			t.Errorf("%s is %s, want active", n, s)
		}
	}
}
