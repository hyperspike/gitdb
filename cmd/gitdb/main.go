// Command gitdb is the user and admin CLI: orgs, repos, tokens and grants over the routers'
// /api/v1 (design §11.4).
package main

import (
	"context"
	"os"
	"os/signal"
	"syscall"

	"github.com/hyperspike/gitdb/internal/cli"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := cli.Main(ctx, os.Args[1:], cli.Env{Stdout: os.Stdout, Stderr: os.Stderr, Stdin: os.Stdin})
	stop()
	os.Exit(code)
}
