// Command git-credential-gitdb is a git credential helper for sessions started with `gitdb
// login` (design §11.2, M3.O1). `gitdb credential install` configures git to use it.
package main

import (
	"context"
	"os"
	"os/signal"

	"github.com/hyperspike/gitdb/internal/cli"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	code := cli.CredentialMain(ctx, os.Args[1:], cli.Env{Stdin: os.Stdin, Stdout: os.Stdout, Stderr: os.Stderr})
	stop()
	os.Exit(code)
}
