//go:build integration && failpoints

package linearizability

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/hyperspike/gitdb/internal/testcluster"
)

// M2.F2: the M1 workload while Nemesis injects one fault at a time. Ambiguous pushes are
// recorded as Unknown ("maybe applied"). The history must still be linearizable, and once
// the faults stop every replica must converge (the cluster's invariant check then runs I1
// and I2).
func TestLinearizableNemesis(t *testing.T) {
	c := testcluster.New(t, testcluster.Options{Nodes: 3, Routers: 2, Reconciler: true, Env: NemesisEnv})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go AdvanceClock(ctx, c)
	var mu sync.Mutex
	faults := map[string]int{}
	counts := Run(t, c, Options{Ops: EnvInt("LIN_OPS", 1000), Clients: EnvInt("LIN_CLIENTS", 16),
		Nemesis: Nemesis(t, c, func(f Fault) { mu.Lock(); faults[f.Kind]++; mu.Unlock() })})
	t.Logf("faults injected: %v", faults)
	if counts["push-applied"] == 0 || counts["push-unknown"]+counts["push-failed"] == 0 {
		t.Errorf("the nemesis didn't disturb anything: %v", counts)
	}
	if _, err := Converge(ctx, c, time.Minute); err != nil {
		t.Fatal(err)
	}
}
