package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"

	"github.com/hyperspike/gitdb/internal/config"
	"github.com/hyperspike/gitdb/internal/failpoint"
)

// Main is the body of a service binary: load cfg from flags, env and file, arm failpoints from
// GITDB_FAILPOINTS (failpoint builds only), and run until SIGINT or SIGTERM. It returns the
// process exit code.
func Main(name string, cfg any, args []string, stderr io.Writer, run func(context.Context) error) int {
	err := config.Load(name, cfg, config.Options{Args: args, Environ: os.Environ()})
	switch {
	case errors.Is(err, config.ErrPrinted):
		return 0
	case err != nil:
		_, _ = fmt.Fprintf(stderr, "%s: %v\n", name, err)
		return 2
	}
	if err := failpoint.LoadEnv(os.Getenv("GITDB_FAILPOINTS")); err != nil {
		_, _ = fmt.Fprintf(stderr, "%s: %v\n", name, err)
		return 2
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx); err != nil {
		_, _ = fmt.Fprintf(stderr, "%s: %v\n", name, err)
		return 1
	}
	return 0
}
