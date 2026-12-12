// Command gitdb-node is the storage node daemon. It runs on Linux only (design §3).
package main

import (
	"context"
	"os"

	"github.com/hyperspike/gitdb/internal/app"
	"github.com/hyperspike/gitdb/internal/config"
)

func main() {
	var cfg config.Node
	os.Exit(app.Main("gitdb-node", &cfg, os.Args[1:], os.Stderr, func(ctx context.Context) error {
		return app.RunNode(ctx, cfg, app.NodeDeps{})
	}))
}
