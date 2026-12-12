//go:build !failpoints

package failpoint

import (
	"context"
	"testing"
)

func TestDisabledBuild(t *testing.T) {
	if err := Inject(context.Background(), NodeHeartbeat); err != nil {
		t.Fatal(err)
	}
	if err := LoadEnv("node/heartbeat=crash"); err == nil {
		t.Fatal("GITDB_FAILPOINTS accepted by a build without failpoints")
	}
	if err := Set(Rule{Name: NodeHeartbeat, Action: Action{Kind: Crash}}); err == nil {
		t.Fatal("Set succeeded without failpoints")
	}
}
