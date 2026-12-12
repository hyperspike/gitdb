// Command gitdb-router is the front-end service: it terminates git over SSH and HTTPS, tees
// pushes to replicas and commits refs (design §2).
package main

import (
	"context"
	"os"

	"github.com/hyperspike/gitdb/internal/app"
	"github.com/hyperspike/gitdb/internal/config"
)

func main() {
	var cfg config.Router
	os.Exit(app.Main("gitdb-router", &cfg, os.Args[1:], os.Stderr, func(ctx context.Context) error {
		return app.RunRouter(ctx, cfg, app.RouterDeps{})
	}))
}
