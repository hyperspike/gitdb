// Command gitdb-reconciler heals replicas and schedules maintenance (design §7).
package main

import (
	"context"
	"os"

	"github.com/hyperspike/gitdb/internal/app"
	"github.com/hyperspike/gitdb/internal/config"
)

func main() {
	var cfg config.Reconciler
	os.Exit(app.Main("gitdb-reconciler", &cfg, os.Args[1:], os.Stderr, func(ctx context.Context) error {
		return app.RunReconciler(ctx, cfg, app.ReconcilerDeps{})
	}))
}
