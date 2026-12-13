package app

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hyperspike/gitdb/internal/config"
)

// Every service refuses to start, before it touches PostgreSQL or a listener, when a secret
// file is readable by others (M4.X1).
func TestServicesRefuseWorldReadableSecrets(t *testing.T) {
	key := filepath.Join(t.TempDir(), "key")
	if err := os.WriteFile(key, []byte("k"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(key, 0o644); err != nil {
		t.Fatal(err)
	}
	dsn := "postgres://u@127.0.0.1:1/db" // never dialled
	ctx := context.Background()

	var r config.Router
	r.PG.DSN, r.HTTPSKeyFile = dsn, key
	var n config.Node
	n.PG.DSN, n.TLS.KeyFile = dsn, key
	var rc config.Reconciler
	rc.PG.DSN, rc.ObjectStore.SecretKeyFile = dsn, key
	for name, run := range map[string]func() error{
		"router":     func() error { return RunRouter(ctx, r, RouterDeps{}) },
		"node":       func() error { return RunNode(ctx, n, NodeDeps{}) },
		"reconciler": func() error { return RunReconciler(ctx, rc, ReconcilerDeps{}) },
	} {
		if err := run(); err == nil || !strings.Contains(err.Error(), "accessible by others") {
			t.Errorf("%s: err = %v, want a refusal of the world-readable key", name, err)
		}
	}
}
