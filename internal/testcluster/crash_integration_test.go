//go:build integration && failpoints

package testcluster

import (
	"testing"
	"time"

	"github.com/hyperspike/gitdb/internal/failpoint"
)

// M0 exit: a crash failpoint stops a node, it restarts with its state, and the invariant
// checker (run at cleanup) passes.
func TestCrashFailpointAndRestart(t *testing.T) {
	c := New(t, Options{Nodes: 3, Routers: 1, Reconciler: true, StubNodes: true})
	seedReplica(t, c)
	if _, err := c.DB.Super.Exec(tctx(t), `UPDATE replicas SET applied_generation = 1`); err != nil {
		t.Fatal(err)
	}
	act, err := failpoint.ParseAction("crash")
	if err != nil {
		t.Fatal(err)
	}
	c.Failpoints(failpoint.Rule{Scope: "n2", Name: failpoint.NodeControlRPC, Action: act})

	cl := c.Client(0, "n2")
	if _, err := cl.Apply(tctx(t), 1, 1); err == nil {
		t.Fatal("apply on a crashing node succeeded")
	}
	deadline := time.Now().Add(10 * time.Second)
	for c.Running("n2") && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if c.Running("n2") || c.Crashes("n2") != 1 {
		t.Fatalf("running %v, crashes %d", c.Running("n2"), c.Crashes("n2"))
	}
	if _, err := c.Client(0, "n1").Apply(tctx(t), 1, 1); err != nil {
		t.Fatalf("n1 unaffected: %v", err)
	}

	failpoint.Reset()
	c.Restart("n2")
	if g, err := cl.Apply(tctx(t), 1, 2); err != nil || g != 2 {
		t.Fatalf("after restart: %d, %v", g, err)
	}
	if _, err := c.DB.Super.Exec(tctx(t), `UPDATE replicas SET applied_generation = 2`); err != nil {
		t.Fatal(err)
	}
}
