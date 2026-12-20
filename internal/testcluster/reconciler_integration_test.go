//go:build integration && failpoints

package testcluster

import (
	"context"
	"hash/fnv"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/hyperspike/gitdb/internal/failpoint"
	"github.com/hyperspike/gitdb/internal/keys"
	"github.com/hyperspike/gitdb/internal/node"
	"github.com/hyperspike/gitdb/internal/store"
	"github.com/hyperspike/gitdb/internal/transport"
	"github.com/hyperspike/gitdb/internal/transport/faulty"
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

// Heal of a replica whose refs share a tip (two branches at one commit, as API writes often
// leave them): its haves go to the sibling once each. A repeated have drew a second ACK from
// upload-pack, which heal then fed to index-pack ("pack signature mismatch") on every retry.
func TestHealSharedTips(t *testing.T) {
	c := New(t, Options{Nodes: 3, Routers: 1, Reconciler: true, Env: reconcilerEnv})
	g, u, src := pushSetup(t, c)
	g.run(src, "branch", "copy")
	g.run(src, "branch", "other")
	g.run(src, "push", "-q", u, "main", "copy", "other")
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

// F8, M2.L3: a node crashes in Apply after moving its refs and before its CAS. On restart,
// recovery finds refs ahead of applied_generation and finishes the job, with no reconciler.
func TestF8CrashDuringApply(t *testing.T) {
	c := New(t, Options{Nodes: 3, Routers: 1})
	g, u, src := pushSetup(t, c)
	g.run(src, "push", "-q", u, "main")
	c.Failpoints(rule(t, "n3", failpoint.NodeApplyBeforeCAS, "crash"))
	g.commit(src, "b", "2")
	g.run(src, "push", "-q", u, "main")
	eventually(t, "n3 to crash", func() bool { return c.Crashes("n3") > 0 })
	c.Failpoints(rule(t, "n3", failpoint.NodeApplyBeforeCAS, "off"))
	if a, gen := applied(t, c, "n3"), generation(t, c); a >= gen {
		t.Fatalf("n3 at %d, repo at %d: the crash didn't leave the CAS undone", a, gen)
	}
	c.Restart("n3")
	eventually(t, "restart recovery to finish the CAS", func() bool { return applied(t, c, "n3") == generation(t, c) })
}

// M2.L3: a current replica whose refs are wrong (here, moved by hand while it was down) is
// repaired on restart without moving its generation.
func TestRestartRepairsRefs(t *testing.T) {
	c := New(t, Options{Nodes: 3, Routers: 1})
	g, u, src := pushSetup(t, c)
	first := g.run(src, "rev-parse", "HEAD")
	g.run(src, "push", "-q", u, "main")
	second := g.commit(src, "b", "2")
	g.run(src, "push", "-q", u, "main")
	var repo int64
	if err := c.DB.Super.QueryRow(tctx(t), `SELECT id FROM repos`).Scan(&repo); err != nil {
		t.Fatal(err)
	}
	dir := node.RepoPath(c.DataDir("n3"), transport.RepoID(repo))
	// The router answers after the first Apply; n3's may still be running.
	eventually(t, "n3 current", func() bool { return applied(t, c, "n3") == generation(t, c) })
	gen := applied(t, c, "n3")
	c.Kill("n3")
	g.run(dir, "update-ref", "refs/heads/main", first)
	g.run(dir, "update-ref", "refs/heads/stray", first)
	c.Restart("n3")
	eventually(t, "n3's refs repaired", func() bool {
		out, _ := g.try(dir, "for-each-ref", "--format=%(refname) %(objectname)")
		return strings.TrimSpace(out) == "refs/heads/main "+second
	})
	if a := applied(t, c, "n3"); a != gen {
		t.Errorf("applied_generation moved from %d to %d", gen, a)
	}
}

func replicaStates(t *testing.T, c *Cluster) map[string]string {
	t.Helper()
	rows, err := c.DB.Super.Query(tctx(t), `SELECT r.node_id, r.state || '@' || r.applied_generation || '/' || p.generation
		FROM replicas r JOIN repos p ON p.id = r.repo_id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var n, s string
		if err := rows.Scan(&n, &s); err != nil {
			t.Fatal(err)
		}
		out[n] = s
	}
	return out
}

// M2.C3: a dead node's replica is replaced. A healing replica goes on the free node, is seeded
// by Heal, becomes healthy once current, and the dead replica becomes removing. Pushes then go
// to the new replica set.
func TestReplaceDeadNode(t *testing.T) {
	c := New(t, Options{Nodes: 4, Routers: 1, Reconciler: true,
		Env: append(reconcilerEnv, "GITDB_HEARTBEAT_TTL=2s", "GITDB_DEAD_AFTER=1s")})
	c.SeedOn("acme/api", false, "n1", "n2", "n3")
	g := newGitClient(t)
	u := c.RepoURL(0, "acme/api", c.Token("alice", "acme", "write"))
	src := t.TempDir()
	g.run(src, "init", "-q")
	g.commit(src, "a", "1")
	g.run(src, "push", "-q", u, "main")
	g.commit(src, "b", "2")
	g.run(src, "push", "-q", u, "main")
	c.Kill("n3")
	tick(t, c, time.Second, "n3 replaced by n4", func() bool {
		s := replicaStates(t, c)
		// n3 may have died before applying generation 2.
		return strings.HasPrefix(s["n3"], "removing@") && s["n4"] == "healthy@2/2"
	})
	g.commit(src, "c", "3")
	g.run(src, "push", "-q", u, "main")
	eventually(t, "n4 to apply the next push", func() bool { return replicaStates(t, c)["n4"] == "healthy@3/3" })
}

// M2.L1, M2.C3: draining a node moves its replicas away while it keeps serving them.
func TestDrainMovesReplicas(t *testing.T) {
	c := New(t, Options{Nodes: 4, Routers: 1, Reconciler: true, Env: reconcilerEnv})
	c.SeedOn("acme/api", false, "n1", "n2", "n3")
	g := newGitClient(t)
	u := c.RepoURL(0, "acme/api", c.Token("alice", "acme", "write"))
	src := t.TempDir()
	g.run(src, "init", "-q")
	g.commit(src, "a", "1")
	g.run(src, "push", "-q", u, "main")
	if _, err := c.DB.Super.Exec(tctx(t), `UPDATE nodes SET state = 'draining' WHERE id = 'n1'`); err != nil {
		t.Fatal(err)
	}
	// Still a full member while draining: a push lands on all three.
	g.commit(src, "b", "2")
	g.run(src, "push", "-q", u, "main")
	// The router answers after the first Apply; the others finish just after.
	eventually(t, "draining n1 to apply the push", func() bool { return replicaStates(t, c)["n1"] == "healthy@2/2" })
	tick(t, c, time.Second, "n1's replica moved to n4", func() bool {
		s := replicaStates(t, c)
		return s["n1"] == "removing@2/2" && s["n4"] == "healthy@2/2"
	})
}

// Placement (design §7, migration 0023): a repo with two replicas on one host is moved to a
// node on another host, seeded like any replacement, and one of the two is given up. It keeps
// taking pushes throughout.
func TestSpreadMovesReplica(t *testing.T) {
	c := New(t, Options{Nodes: 4, Routers: 1, Reconciler: true, Env: reconcilerEnv})
	c.SeedOn("acme/api", false, "n1", "n2", "n3")
	if _, err := c.DB.Super.Exec(tctx(t), `UPDATE nodes SET host = CASE id
		WHEN 'n1' THEN 'h1' WHEN 'n2' THEN 'h1' WHEN 'n3' THEN 'h2' ELSE 'h3' END`); err != nil {
		t.Fatal(err)
	}
	g := newGitClient(t)
	u := c.RepoURL(0, "acme/api", c.Token("alice", "acme", "write"))
	src := t.TempDir()
	g.run(src, "init", "-q")
	g.commit(src, "a", "1")
	g.run(src, "push", "-q", u, "main")
	tick(t, c, time.Second, "a replica moved off h1 onto n4", func() bool {
		s := replicaStates(t, c)
		gone := 0
		for _, n := range []string{"n1", "n2"} {
			if strings.HasPrefix(s[n], "removing@") {
				gone++
			}
		}
		return s["n4"] == "healthy@1/1" && gone == 1 && s["n3"] == "healthy@1/1"
	})
	g.commit(src, "b", "2")
	g.run(src, "push", "-q", u, "main")
	eventually(t, "n4 to apply the next push", func() bool { return replicaStates(t, c)["n4"] == "healthy@2/2" })
}

// M2.L1: the operator's node states, as `gitdb-admin node` sets them.
func TestSetNodeState(t *testing.T) {
	c := New(t, Options{Nodes: 2, Routers: 1})
	dsn := c.DB.DSN("gitdb_migrator")
	steps := []struct {
		action, want string
		ok           bool
	}{
		{"drain", "draining", true},
		{"drain", "draining", true}, // idempotent
		{"undrain", "active", true},
		{"undrain", "active", true},
		{"dead", "dead", true},
		{"undrain", "dead", false}, // a dead node stays dead
		{"drain", "dead", false},
		{"revive", "dead", false},
	}
	for _, s := range steps {
		_, err := store.SetNodeState(tctx(t), dsn, "n2", s.action)
		if (err == nil) != s.ok {
			t.Fatalf("%s: err = %v, want ok=%v", s.action, err, s.ok)
		}
		var st string
		if err := c.DB.Super.QueryRow(tctx(t), `SELECT state FROM nodes WHERE id = 'n2'`).Scan(&st); err != nil || st != s.want {
			t.Fatalf("after %s: state %q (%v), want %q", s.action, st, err, s.want)
		}
	}
	var audits int
	if err := c.DB.Super.QueryRow(tctx(t), `SELECT count(*) FROM audit_log WHERE action LIKE 'node.%'`).Scan(&audits); err != nil || audits != 3 {
		t.Fatalf("%d node audit rows (%v), want 3", audits, err)
	}
}

// hashReplica is the router's locality pick among nodes (router.choose with equal load).
func hashReplica(repo transport.RepoID, nodes []transport.NodeID) transport.NodeID {
	h := fnv.New32a()
	_, _ = h.Write([]byte(strconv.FormatInt(int64(repo), 10)))
	return nodes[h.Sum32()%uint32(len(nodes))] // #nosec G115 -- small
}

// M2.L2: a node whose reads fail is skipped for that read, and after breaker_failures the
// router stops choosing it until a probe after breaker_cooldown succeeds.
func TestCircuitBreaker(t *testing.T) {
	c := New(t, Options{Nodes: 3, Routers: 1, Env: []string{"GITDB_BREAKER_FAILURES=3", "GITDB_BREAKER_COOLDOWN=10s"}})
	repo := c.Seed("acme/api", false)
	g := newGitClient(t)
	u := c.RepoURL(0, "acme/api", c.Token("alice", "acme", "write"))
	src := t.TempDir()
	g.run(src, "init", "-q")
	g.commit(src, "a", "1")
	g.run(src, "push", "-q", u, "main")
	bad := hashReplica(repo, c.Nodes())
	c.Faults().Set(bad, faulty.UploadPack, faulty.Rule{Drop: true})
	for i := range 4 {
		// Every read succeeds on another replica. An ls-remote is two upload-pack calls
		// (advertisement and ls-refs), so the third failure is in the second one.
		g.run(src, "ls-remote", u)
		if open := c.Metric(0, "gitdb_router_breakers_open"); (i >= 1) != (open == 1) {
			t.Fatalf("after %d failed reads on %s, %v breakers open", i+1, bad, open)
		}
	}
	// The node recovers; once the cooldown passes a probe closes the breaker.
	c.Faults().Clear(bad, faulty.UploadPack)
	c.Clock().Advance(10 * time.Second)
	g.run(src, "ls-remote", u)
	if open := c.Metric(0, "gitdb_router_breakers_open"); open != 0 {
		t.Fatalf("%v breakers open after a successful probe", open)
	}
}

// M2.C5: router_keys rotation in real PostgreSQL time. A new key is published lead ahead of
// its start, starts a rotation after the previous one, and verifies for two periods; expired
// keys are deleted.
func TestRouterKeyRotation(t *testing.T) {
	c := New(t, Options{})
	kek, err := keys.LoadFileKEK(c.kekFile)
	if err != nil {
		t.Fatal(err)
	}
	s := store.ReconcilerStore{Pool: c.DB.Pool(t, "gitdb_reconciler")}
	newKey := func(ctx context.Context) (string, []byte, error) { return keys.NewRouterKey(ctx, kek) }
	const rotation, lead = 3 * time.Second, time.Second
	rotate := func() (bool, int64) {
		t.Helper()
		added, deleted, err := s.RotateRouterKeys(tctx(t), rotation, lead, newKey)
		if err != nil {
			t.Fatal(err)
		}
		return added, deleted
	}
	type row struct{ nb, na float64 } // seconds from now
	rows := func() []row {
		t.Helper()
		rs, err := c.DB.Super.Query(tctx(t), `SELECT extract(epoch FROM not_before - now()), extract(epoch FROM not_after - now())
			FROM router_keys ORDER BY not_before`)
		if err != nil {
			t.Fatal(err)
		}
		out, err := pgx.CollectRows(rs, func(r pgx.CollectableRow) (row, error) {
			var x row
			return x, r.Scan(&x.nb, &x.na)
		})
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	if added, _ := rotate(); !added {
		t.Fatal("no first key")
	}
	if r := rows(); len(r) != 1 || r[0].nb < 0.5 || r[0].nb > 1.5 || r[0].na < 6.5 || r[0].na > 7.5 {
		t.Fatalf("first key %+v, want start ≈ +1s and end ≈ +7s", r)
	}
	if added, _ := rotate(); added {
		t.Fatal("second key added at once")
	}
	// The first key's period ends at +4s; the next is due lead before that.
	time.Sleep(3200 * time.Millisecond)
	if added, _ := rotate(); !added {
		t.Fatal("no key when due")
	}
	r := rows()
	// It starts at the later of one rotation after the first and lead from now (the sleep
	// overshoots a little), so never early.
	if len(r) != 2 || r[1].nb-r[0].nb < 2.95 || r[1].nb-r[0].nb > 3.5 || r[1].nb < 0.9 {
		t.Fatalf("keys %+v, want the second to start one rotation after the first", r)
	}
	// Routers can unwrap them.
	ks, err := store.LoadRouterKeys(tctx(t), c.DB.Pool(t, "gitdb_router"), kek)
	if err != nil || len(ks) != 2 {
		t.Fatalf("router loaded %d keys: %v", len(ks), err)
	}
	time.Sleep(time.Duration(r[0].na*float64(time.Second)) + 200*time.Millisecond)
	if _, deleted := rotate(); deleted != 1 {
		t.Fatalf("deleted %d expired keys, want 1", deleted)
	}
	// A wrapped secret copied to another kid doesn't unwrap (the AAD binds the kid).
	if _, err := c.DB.Super.Exec(tctx(t), `INSERT INTO router_keys SELECT 'evil', secret_wrapped, not_before, not_after FROM router_keys LIMIT 1`); err != nil {
		t.Fatal(err)
	}
	if _, err := store.LoadRouterKeys(tctx(t), c.DB.Pool(t, "gitdb_router"), kek); err == nil {
		t.Fatal("a secret moved to another kid unwrapped")
	}
}

// M2.C5: the reconciler publishes a key and every router loads it on its next refresh.
func TestRoutersLoadRotatedKeys(t *testing.T) {
	c := New(t, Options{Nodes: 1, Routers: 2, Reconciler: true})
	eventually(t, "a router key", func() bool {
		var n int
		_ = c.DB.Super.QueryRow(tctx(t), `SELECT count(*) FROM router_keys`).Scan(&n)
		return n == 1
	})
	tick(t, c, time.Minute, "both routers to load it", func() bool { return c.Ring(0).Len() == 1 && c.Ring(1).Len() == 1 })
}
