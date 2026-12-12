//go:build integration && failpoints

package linearizability

import (
	"context"
	"fmt"
	"math/rand/v2"
	"sync"
	"testing"
	"time"

	"github.com/hyperspike/gitdb/internal/failpoint"
	"github.com/hyperspike/gitdb/internal/testcluster"
	"github.com/hyperspike/gitdb/internal/transport/faulty"
)

// M2.F2: the M1 workload while a nemesis injects one fault at a time: a node killed and
// restarted, a node partitioned from the routers, latency on one node's Apply, a router
// dying at a random point of the write path, and a lost COMMIT acknowledgement (F12, which
// stands in for a PostgreSQL failover in-process; scripts/failover.sh does the real one).
// Ambiguous pushes are recorded as Unknown ("maybe applied"). The history must still be
// linearizable, and once the faults stop every replica must converge (the cluster's
// invariant check then runs I1 and I2).
func TestLinearizableNemesis(t *testing.T) {
	c := testcluster.New(t, testcluster.Options{Nodes: 3, Routers: 2, Reconciler: true,
		Env: []string{"GITDB_HEAL_AFTER=200ms", "GITDB_HEARTBEAT_INTERVAL=1s", "GITDB_TXN_TTL=5s",
			"GITDB_INCOMING_SWEEP_INTERVAL=1s", "GITDB_APPLY_TIMEOUT=2s"}})
	var (
		mu     sync.Mutex
		faults = map[string]int{}
	)
	nemesis := func(ctx context.Context) {
		// #nosec G404 -- fault choices, not secrets
		rng := rand.New(rand.NewPCG(uint64(time.Now().UnixNano()), 7))
		// The reconciler's loops and the routers' breakers run on the fake clock.
		clockDone := make(chan struct{})
		go func() {
			defer close(clockDone)
			for ctx.Err() == nil {
				c.Clock().Advance(250 * time.Millisecond)
				time.Sleep(100 * time.Millisecond)
			}
		}()
		defer func() { <-clockDone }()
		pause := func(d time.Duration) bool {
			select {
			case <-ctx.Done():
				return false
			case <-time.After(d):
				return true
			}
		}
		nodes := c.Nodes()
		points := []string{failpoint.RouterAfterPrepared, failpoint.RouterAfterPromote, failpoint.RouterAfterCommit,
			failpoint.RouterAfterApply, failpoint.RouterBeforeCommit}
		for pause(time.Duration(500+rng.IntN(1000)) * time.Millisecond) {
			n := nodes[rng.IntN(len(nodes))]
			hold := time.Duration(500+rng.IntN(1500)) * time.Millisecond
			var kind string
			switch rng.IntN(5) {
			case 0:
				kind = "kill"
				c.Kill(n)
				pause(hold)
				c.Restart(n)
			case 1:
				kind = "partition"
				c.Partition(n)
				pause(hold)
				c.Heal(n)
			case 2:
				kind = "apply-latency"
				c.Faults().Set(n, faulty.Apply, faulty.Rule{Delay: time.Duration(200+rng.IntN(800)) * time.Millisecond})
				pause(hold)
				c.Faults().Clear(n, faulty.Apply)
			case 3:
				r := fmt.Sprintf("r%d", 1+rng.IntN(2))
				p := points[rng.IntN(len(points))]
				kind = "router-crash " + p
				c.Failpoints(mustRule(t, r, p, "crash"))
				pause(hold)
				failpoint.Reset()
			case 4:
				kind = "commit-ack-lost"
				p := failpoint.RouterCommitLostAck
				if rng.IntN(2) == 0 {
					p = failpoint.RouterCommitLostBefore
				}
				c.Failpoints(mustRule(t, fmt.Sprintf("r%d", 1+rng.IntN(2)), p, "error(connection reset)"))
				pause(hold)
				failpoint.Reset()
			}
			mu.Lock()
			faults[kind]++
			mu.Unlock()
		}
	}
	counts := workload(t, c, envInt("LIN_OPS", 1000), envInt("LIN_CLIENTS", 16), nemesis)
	t.Logf("faults injected: %v", faults)
	if counts["push-applied"] == 0 || counts["push-unknown"]+counts["push-failed"] == 0 {
		t.Errorf("the nemesis didn't disturb anything: %v", counts)
	}

	// Every fault is over; the cluster must converge.
	deadline := time.Now().Add(time.Minute)
	for {
		c.Clock().Advance(250 * time.Millisecond)
		var behind, open int
		if err := c.DB.Super.QueryRow(context.Background(), `
			SELECT (SELECT count(*) FROM replicas r JOIN repos p ON p.id = r.repo_id WHERE r.applied_generation < p.generation),
			       (SELECT count(*) FROM txns WHERE finished_at IS NULL)`).Scan(&behind, &open); err != nil {
			t.Fatal(err)
		}
		if behind == 0 && open == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("not converged a minute after the faults: %d replicas behind, %d open txns", behind, open)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func mustRule(t *testing.T, scope, name, action string) failpoint.Rule {
	a, err := failpoint.ParseAction(action)
	if err != nil {
		t.Fatal(err)
	}
	return failpoint.Rule{Scope: scope, Name: name, Action: a}
}
