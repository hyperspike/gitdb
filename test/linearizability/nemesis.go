//go:build integration && failpoints

package linearizability

import (
	"context"
	"fmt"
	"math/rand/v2"
	"testing"
	"time"

	"github.com/hyperspike/gitdb/internal/failpoint"
	"github.com/hyperspike/gitdb/internal/testcluster"
	"github.com/hyperspike/gitdb/internal/transport/faulty"
)

// NemesisEnv is the cluster configuration the nemesis expects: fast heals and sweeps.
var NemesisEnv = []string{"GITDB_HEAL_AFTER=200ms", "GITDB_HEARTBEAT_INTERVAL=1s", "GITDB_TXN_TTL=5s",
	"GITDB_INCOMING_SWEEP_INTERVAL=1s", "GITDB_APPLY_TIMEOUT=2s"}

// Fault is one fault the nemesis injected.
type Fault struct {
	Kind, Target string
	Start, End   time.Time
}

// AdvanceClock moves c's fake clock 250ms every 100ms until ctx ends, so the reconciler's
// loops, the nodes' sweeps and the routers' breakers run.
func AdvanceClock(ctx context.Context, c *testcluster.Cluster) {
	for ctx.Err() == nil {
		c.Clock().Advance(250 * time.Millisecond)
		select {
		case <-ctx.Done():
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// Nemesis returns a fault injector for c (M2.F2): until its ctx ends it injects one fault at a
// time for 0.5–2s, with 0.5–1.5s between faults, and reports each to onFault once it is over.
// The faults: a node killed and restarted, a node partitioned from the routers, latency on
// one node's Apply, a router dying at a random write-path point, and a lost COMMIT
// acknowledgement (F12's in-process stand-in for a PostgreSQL failover).
func Nemesis(t testing.TB, c *testcluster.Cluster, onFault func(Fault)) func(ctx context.Context) {
	return func(ctx context.Context) {
		// #nosec G404 -- fault choices, not secrets
		rng := rand.New(rand.NewPCG(uint64(time.Now().UnixNano()), 7))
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
			f := Fault{Target: string(n), Start: time.Now()}
			switch rng.IntN(5) {
			case 0:
				f.Kind = "kill"
				c.Kill(n)
				pause(hold)
				c.Restart(n)
			case 1:
				f.Kind = "partition"
				c.Partition(n)
				pause(hold)
				c.Heal(n)
			case 2:
				f.Kind = "apply-latency"
				c.Faults().Set(n, faulty.Apply, faulty.Rule{Delay: time.Duration(200+rng.IntN(800)) * time.Millisecond})
				pause(hold)
				c.Faults().Clear(n, faulty.Apply)
			case 3:
				f.Target = fmt.Sprintf("r%d", 1+rng.IntN(2))
				f.Kind = "router-crash " + points[rng.IntN(len(points))]
				c.Failpoints(mustRule(t, f.Target, f.Kind[len("router-crash "):], "crash"))
				pause(hold)
				failpoint.Reset()
			case 4:
				f.Target = fmt.Sprintf("r%d", 1+rng.IntN(2))
				p := failpoint.RouterCommitLostAck
				if rng.IntN(2) == 0 {
					p = failpoint.RouterCommitLostBefore
				}
				f.Kind = "commit-ack-lost " + p
				c.Failpoints(mustRule(t, f.Target, p, "error(connection reset)"))
				pause(hold)
				failpoint.Reset()
			}
			f.End = time.Now()
			onFault(f)
		}
	}
}

// Converge waits until every replica of every repo is current and no txn is open, and
// returns how long that took.
func Converge(ctx context.Context, c *testcluster.Cluster, timeout time.Duration) (time.Duration, error) {
	start := time.Now()
	for {
		var behind, open int
		if err := c.DB.Super.QueryRow(ctx, `
			SELECT (SELECT count(*) FROM replicas r JOIN repos p ON p.id = r.repo_id WHERE r.applied_generation < p.generation),
			       (SELECT count(*) FROM txns WHERE finished_at IS NULL)`).Scan(&behind, &open); err != nil {
			return time.Since(start), err
		}
		if behind == 0 && open == 0 {
			return time.Since(start), nil
		}
		if time.Since(start) > timeout {
			return time.Since(start), fmt.Errorf("not converged after %v: %d replicas behind, %d open txns", timeout, behind, open)
		}
		select {
		case <-ctx.Done():
			return time.Since(start), ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}

func mustRule(t testing.TB, scope, name, action string) failpoint.Rule {
	a, err := failpoint.ParseAction(action)
	if err != nil {
		t.Fatal(err)
	}
	return failpoint.Rule{Scope: scope, Name: name, Action: a}
}
