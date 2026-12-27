package reconciler_test

import (
	"context"
	"testing"

	"github.com/hyperspike/gitdb/internal/reconciler"
)

// While gitdb is read-only, a loop that changes repos doesn't run; the others do.
func TestPassPausesWhileReadOnly(t *testing.T) {
	t.Parallel()
	ro := true
	r := reconciler.New(reconciler.Config{ReadOnly: func(context.Context) (string, bool) { return "upgrade", ro }})
	runs := map[string]int{}
	loop := func(name string, changes bool) reconciler.Loop {
		return reconciler.Loop{Name: name, Changes: changes, Run: func(context.Context) error { runs[name]++; return nil }}
	}
	ctx := context.Background()
	r.Pass(ctx, loop("transfer", true))
	r.Pass(ctx, loop("heal", false))
	if runs["transfer"] != 0 || runs["heal"] != 1 {
		t.Fatalf("read-only: %v", runs)
	}
	ro = false
	r.Pass(ctx, loop("transfer", true))
	if runs["transfer"] != 1 {
		t.Fatalf("writable: %v", runs)
	}
	for _, l := range r.Loops() {
		switch l.Name {
		case "heal", "replace", "mark-dead", "backup", "status", "sweep-txns":
			if l.Changes {
				t.Errorf("%s pauses", l.Name)
			}
		case "transfer", "erasure", "purge-deleted", "maintenance", "pool-sync", "import-scan":
			if !l.Changes {
				t.Errorf("%s doesn't pause", l.Name)
			}
		}
	}
}
