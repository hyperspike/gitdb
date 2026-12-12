//go:build integration && failpoints

package testcluster

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hyperspike/gitdb/internal/failpoint"
	"github.com/hyperspike/gitdb/internal/node"
	"github.com/hyperspike/gitdb/internal/transport"
	"github.com/hyperspike/gitdb/internal/transport/faulty"
)

// The M2.F1 fault rows (design §12). F8 and F12 are in reconciler_integration_test.go and
// fault_integration_test.go; F29 is keys.TestRingRotation.

// sweepEnv runs every reconciler loop and the nodes' incoming sweep fast.
var sweepEnv = append(append([]string{}, reconcilerEnv...), "GITDB_TXN_TTL=1s", "GITDB_INCOMING_SWEEP_INTERVAL=1s")

// incomingDirs lists every node's incoming/<txid> directories, and backdates them past the
// sweep's one-minute grace (which is in real time).
func incomingDirs(t *testing.T, c *Cluster, backdate bool) []string {
	t.Helper()
	var out []string
	old := time.Now().Add(-time.Hour)
	for _, n := range c.Nodes() {
		entries, _ := os.ReadDir(filepath.Join(c.DataDir(n), "incoming"))
		for _, e := range entries {
			p := filepath.Join(c.DataDir(n), "incoming", e.Name())
			out = append(out, p)
			if backdate {
				_ = os.Chtimes(p, old, old)
			}
		}
	}
	return out
}

// crashedPush pushes main through a router whose crash failpoint is armed, then disarms it.
// The connection drops with no response. curl resends a request whose reused keep-alive
// connection died before any response byte, so the point stays armed until the push is over;
// each resend is its own txn, left behind like the first. git must not report the ref as
// updated (it may still exit 0: the status is in its porcelain output).
func crashedPush(t *testing.T, c *Cluster, g *gitClient, src, u string) {
	t.Helper()
	before := c.RouterCrashes("r1")
	out, _ := g.try(src, "push", "--porcelain", u, "main")
	failpoint.Reset()
	eventually(t, "the crash point to fire", func() bool { return c.RouterCrashes("r1") > before })
	for l := range strings.SplitSeq(out, "\n") {
		if strings.HasPrefix(l, " \trefs/heads/main") || strings.HasPrefix(l, "*\trefs/heads/main") {
			t.Fatalf("git reported a push through a crashed router as done:\n%s", out)
		}
	}
}

func repoID(t *testing.T, c *Cluster) transport.RepoID {
	t.Helper()
	var id int64
	if err := c.DB.Super.QueryRow(tctx(t), `SELECT id FROM repos`).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return transport.RepoID(id)
}

// F4: the router dies after every replica prepared and before Promote. The client's
// connection drops. The txn is aborted after txn_ttl and every quarantine is deleted.
func TestF4RouterDiesAfterPrepared(t *testing.T) {
	c := New(t, Options{Nodes: 3, Routers: 1, Reconciler: true, Env: sweepEnv})
	g, u, src := pushSetup(t, c)
	g.run(src, "push", "-q", u, "main")
	before := pgRefs(t, c)
	g.commit(src, "a", "2")
	c.Failpoints(rule(t, "r1", failpoint.RouterAfterPrepared, "crash"))
	crashedPush(t, c, g, src, u)
	if len(incomingDirs(t, c, true)) == 0 {
		t.Fatal("no quarantine left behind: the crash cleaned up")
	}
	tick(t, c, time.Second, "txn aborted and quarantines swept", func() bool {
		return txnStates(t, c)["preparing"] == 0 && len(incomingDirs(t, c, true)) == 0
	})
	if s := txnStates(t, c); s["aborted"] < 1 || s["preparing"]+s["promoted"] != 0 {
		t.Fatalf("txns %v", s)
	}
	if after := pgRefs(t, c); after["refs/heads/main"] != before["refs/heads/main"] {
		t.Fatalf("refs moved: %v -> %v", before, after)
	}
	g.run(src, "push", "-q", u, "main")
}

// F5: the router dies after Promote and before the commit. The objects are in every
// replica's object store but referenced by nothing, and can't be fetched.
func TestF5RouterDiesAfterPromote(t *testing.T) {
	c := New(t, Options{Nodes: 3, Routers: 1, Reconciler: true, Env: sweepEnv})
	g, u, src := pushSetup(t, c)
	old := g.run(src, "rev-parse", "HEAD")
	g.commit(src, "a", "2")
	g.run(src, "push", "-q", u, "main")
	orphan := g.commit(src, "secret", "not for anyone")
	c.Failpoints(rule(t, "r1", failpoint.RouterAfterPromote, "crash"))
	crashedPush(t, c, g, src, u)
	repo := repoID(t, c)
	for _, n := range c.Nodes() {
		if _, err := g.try(node.RepoPath(c.DataDir(n), repo), "cat-file", "-e", orphan); err != nil {
			t.Fatalf("%s doesn't have the promoted commit: %v", n, err)
		}
	}
	tick(t, c, time.Second, "promoted txns aborted", func() bool {
		s := txnStates(t, c)
		return s["aborted"] >= 1 && s["promoted"] == 0
	})
	// Not advertised, and not fetchable by id.
	if out := g.run(src, "ls-remote", u); strings.Contains(out, orphan) {
		t.Fatalf("orphan advertised:\n%s", out)
	}
	dst := t.TempDir()
	g.run(dst, "init", "-q")
	// Protocol v2 upload-pack ignores allow*SHA1InWant; the node checks wants itself.
	for _, v := range []string{"0", "2"} {
		if out, err := g.try(dst, "-c", "protocol.version="+v, "fetch", u, orphan); err == nil {
			t.Fatalf("protocol v%s fetched an unreferenced commit by id:\n%s", v, out)
		}
	}
	// A reachable commit that isn't a tip may be fetched by id (v2).
	g.run(dst, "fetch", "-q", u, old)
	g.run(dst, "cat-file", "-e", old)
}

// F6 and F7: the router dies after the commit, before Apply and before replying. The push is
// durable though the client saw an error; a retry reports it up to date; the reconciler heals
// every replica.
func TestF6F7RouterDiesAfterCommit(t *testing.T) {
	c := New(t, Options{Nodes: 3, Routers: 1, Reconciler: true, Env: reconcilerEnv})
	g, u, src := pushSetup(t, c)
	g.run(src, "push", "-q", u, "main")
	want := g.commit(src, "a", "2")
	c.Failpoints(rule(t, "r1", failpoint.RouterAfterCommit, "crash"))
	crashedPush(t, c, g, src, u)
	if pgRefs(t, c)["refs/heads/main"] != want {
		t.Fatal("the commit before the crash isn't durable")
	}
	// F7: the client retries; nothing is left to do.
	if out := g.run(src, "push", u, "main"); !strings.Contains(out, "up-to-date") {
		t.Fatalf("retry after an ambiguous push:\n%s", out)
	}
	// F6: every replica reaches the committed generation.
	tick(t, c, 200*time.Millisecond, "replicas healed", func() bool {
		for _, n := range c.Nodes() {
			if applied(t, c, n) != generation(t, c) {
				return false
			}
		}
		return true
	})

	// F7 after Apply: the reply alone is lost.
	want = g.commit(src, "a", "3")
	c.Failpoints(rule(t, "r1", failpoint.RouterAfterApply, "crash"))
	crashedPush(t, c, g, src, u)
	if pgRefs(t, c)["refs/heads/main"] != want {
		t.Fatal("the applied push isn't durable")
	}
	if out := g.run(src, "push", u, "main"); !strings.Contains(out, "up-to-date") {
		t.Fatalf("retry:\n%s", out)
	}
}

// F9: a stale Apply arrives after a heal jumped past it, and Applies arrive twice. Both are
// no-ops: applied_generation never moves backwards and refs don't change.
func TestF9StaleAndDuplicateApply(t *testing.T) {
	c := New(t, Options{Nodes: 3, Routers: 1, Reconciler: true, Env: reconcilerEnv})
	g, u, src := pushSetup(t, c)
	c.Faults().Set("n3", faulty.Apply, faulty.Rule{Drop: true})
	for i := range 3 {
		g.commit(src, "a", string(rune('0'+i)))
		g.run(src, "push", "-q", u, "main")
	}
	c.Faults().Clear("n3", faulty.Apply)
	gen := generation(t, c)
	tick(t, c, 200*time.Millisecond, "n3 healed", func() bool { return applied(t, c, "n3") == gen })
	refsBefore := g.run(node.RepoPath(c.DataDir("n3"), repoID(t, c)), "for-each-ref")
	for stale := transport.Generation(1); stale < transport.Generation(gen); stale++ {
		got, err := c.Client(0, "n3").Apply(tctx(t), repoID(t, c), stale)
		if err != nil || int64(got) != gen {
			t.Fatalf("stale Apply(%d): got %d, %v; want a no-op at %d", stale, got, err, gen)
		}
	}
	if applied(t, c, "n3") != gen || g.run(node.RepoPath(c.DataDir("n3"), repoID(t, c)), "for-each-ref") != refsBefore {
		t.Fatal("a stale Apply changed n3")
	}
	// Every Apply sent twice, as a retried request would arrive.
	for _, n := range c.Nodes() {
		c.Faults().Set(n, faulty.Apply, faulty.Rule{Duplicate: true})
	}
	g.commit(src, "a", "dup")
	g.run(src, "push", "-q", u, "main")
	eventually(t, "every replica current", func() bool {
		for _, n := range c.Nodes() {
			if applied(t, c, n) != generation(t, c) {
				return false
			}
		}
		return true
	})
}

// F11: a node cut off from the routers and from PostgreSQL (its heartbeats fail). Writes and
// reads carry on without it; it falls behind and is healed when the partition ends.
func TestF11NodePartitioned(t *testing.T) {
	c := New(t, Options{Nodes: 3, Routers: 1, Reconciler: true,
		Env: append(append([]string{}, reconcilerEnv...), "GITDB_HEARTBEAT_TTL=3s", "GITDB_DEAD_AFTER=1h")})
	g, u, src := pushSetup(t, c)
	g.run(src, "push", "-q", u, "main")
	c.Partition("n3")
	c.Failpoints(rule(t, "n3", failpoint.NodeHeartbeat, "error"))
	tick(t, c, time.Second, "n3's heartbeat to go stale", func() bool {
		var stale bool
		_ = c.DB.Super.QueryRow(tctx(t), `SELECT last_heartbeat < now() - interval '3 seconds' FROM nodes WHERE id = 'n3'`).Scan(&stale)
		return stale
	})
	stuck := applied(t, c, "n3")
	var last string
	for i := range 3 {
		last = g.commit(src, "a", string(rune('a'+i)))
		g.run(src, "push", "-q", u, "main")
		if refs := g.run(src, "ls-remote", u); !strings.Contains(refs, last) {
			t.Fatalf("read during the partition doesn't show the last push:\n%s", refs)
		}
	}
	if applied(t, c, "n3") != stuck {
		t.Fatal("a partitioned node advanced")
	}
	c.Heal("n3")
	c.Failpoints(rule(t, "n3", failpoint.NodeHeartbeat, "off"))
	gen := generation(t, c)
	tick(t, c, time.Second, "n3 healed after the partition", func() bool { return applied(t, c, "n3") == gen })
}

// F16: the reconciler leader dies. The standby takes the advisory lock and the loops carry
// on: a replica that falls behind afterwards is still healed.
func TestF16ReconcilerLeaderDies(t *testing.T) {
	c := New(t, Options{Nodes: 3, Routers: 1, Reconciler: true,
		Env: append(append([]string{}, reconcilerEnv...), "GITDB_RECONCILER_LOCK_POLL=200ms")})
	standby := c.StartReconciler()
	tick(t, c, 200*time.Millisecond, "one leader", func() bool {
		return c.ReconcilerMetric(0, "gitdb_reconciler_leader")+c.ReconcilerMetric(standby, "gitdb_reconciler_leader") == 1
	})
	leader := 0
	if c.ReconcilerMetric(standby, "gitdb_reconciler_leader") == 1 {
		leader, standby = standby, 0
	}
	c.KillReconciler(leader)
	tick(t, c, 200*time.Millisecond, "the standby to lead", func() bool { return c.ReconcilerMetric(standby, "gitdb_reconciler_leader") == 1 })

	g, u, src := pushSetup(t, c)
	c.Faults().Set("n2", faulty.Apply, faulty.Rule{Drop: true})
	g.run(src, "push", "-q", u, "main")
	c.Faults().Clear("n2", faulty.Apply)
	gen := generation(t, c)
	tick(t, c, 200*time.Millisecond, "the new leader to heal n2", func() bool { return applied(t, c, "n2") == gen })
}

// F26: a router crashes mid-push. The client retries against another router and succeeds;
// the crashed push's txn is cleaned up as F4.
func TestF26RouterCrashClientRetries(t *testing.T) {
	c := New(t, Options{Nodes: 3, Routers: 2, Reconciler: true, Env: sweepEnv})
	g, u, src := pushSetup(t, c)
	g.run(src, "push", "-q", u, "main")
	want := g.commit(src, "a", "2")
	c.Failpoints(rule(t, "r1", failpoint.RouterBeforePromote, "crash"))
	crashedPush(t, c, g, src, u)
	u2 := strings.Replace(u, strings.TrimPrefix(c.GitURL(0), "http://"), strings.TrimPrefix(c.GitURL(1), "http://"), 1)
	g.run(src, "push", "-q", u2, "main")
	if pgRefs(t, c)["refs/heads/main"] != want {
		t.Fatal("the retry through r2 didn't land")
	}
	incomingDirs(t, c, true)
	tick(t, c, time.Second, "r1's txn aborted and swept", func() bool {
		s := txnStates(t, c)
		return s["preparing"] == 0 && s["promoted"] == 0 && len(incomingDirs(t, c, true)) == 0
	})
}
