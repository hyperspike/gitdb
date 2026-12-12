//go:build integration

package linearizability

import (
	"os"
	"testing"

	"github.com/hyperspike/gitdb/internal/testcluster"
)

func TestMain(m *testing.M) { os.Exit(testcluster.Main(m)) }

// M1.T3: many clients push and fetch real git against a cluster; the history must be
// linearizable per repo (plan §4.5). Read-your-writes (I3) needs no separate check here: a
// client's fetch starts after its push returned, so real-time order already puts the fetch after
// the push, and porcupine rejects any read of an older state. Reads go through both routers.
// LIN_OPS (default 1000) and LIN_CLIENTS (default 16) size it; the M1 exit run uses
// LIN_OPS=10000.
func TestLinearizable(t *testing.T) {
	c := testcluster.New(t, testcluster.Options{Nodes: 3, Routers: 2})
	counts := Run(t, c, Options{Ops: EnvInt("LIN_OPS", 1000), Clients: EnvInt("LIN_CLIENTS", 16)})
	if counts["push-applied"] == 0 || counts["push-rejected"] == 0 || counts["read"] == 0 {
		t.Errorf("workload didn't exercise every outcome: %v", counts)
	}
}
