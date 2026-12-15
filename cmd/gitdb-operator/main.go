// Command gitdb-operator runs gitdb-node pods on Kubernetes through their lifecycle: adding,
// draining and retiring, replacing lost ones, and rolling upgrades in order (M4.K1).
package main

import (
	"context"
	"os"

	"github.com/hyperspike/gitdb/internal/app"
	"github.com/hyperspike/gitdb/internal/config"
)

func main() {
	var cfg config.Operator
	os.Exit(app.Main("gitdb-operator", &cfg, os.Args[1:], os.Stderr, func(ctx context.Context) error {
		return app.RunOperator(ctx, cfg, app.OperatorDeps{})
	}))
}
