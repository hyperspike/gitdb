package main

import (
	"context"
	"errors"
	"flag"
	"io"
	"os"
	"strings"

	"github.com/hyperspike/gitdb/internal/pitr"
	"github.com/hyperspike/gitdb/internal/store"
)

// pitrResync is gitdb-admin pitr-resync (M4.B3).
func pitrResync(ctx context.Context, args []string, out io.Writer) error {
	fs := flag.NewFlagSet("pitr-resync", flag.ContinueOnError)
	dsn := fs.String("dsn", os.Getenv("GITDB_ADMIN_DSN"), "PostgreSQL DSN (gitdb_reconciler)")
	repo := fs.Int64("repo", 0, "only this repo id")
	dry := fs.Bool("dry-run", false, "only report the diverged replicas")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *dsn == "" {
		return errors.New("no database: set --dsn or GITDB_ADMIN_DSN")
	}
	pool, err := store.Open(ctx, *dsn)
	if err != nil {
		return err
	}
	defer pool.Close()
	nodes, _, closeNodes, err := remoteNodes(ctx, *dsn, pool)
	if err != nil {
		return err
	}
	defer closeNodes()
	rep, err := pitr.Find(ctx, pool, nodes, *repo)
	if err != nil {
		return err
	}
	w := &errWriter{w: out}
	w.printf("compared %d replicas; %d repos diverged\n", rep.Checked, len(rep.Diverged))
	if len(rep.Unreachable) > 0 {
		w.printf("unreachable (run again once they are up): %s\n", strings.Join(rep.Unreachable, " "))
	}
	for _, d := range rep.Diverged {
		w.printf("repo %d at generation %d: %d ref(s) differ on %s\n", d.Repo, d.Generation, len(d.Refs), strings.Join(d.Nodes, ", "))
		if *dry {
			continue
		}
		gen, err := pitr.Resync(ctx, pool, d)
		if err != nil {
			w.printf("  not resynced: %v\n", err)
			continue
		}
		w.printf("  now at generation %d; the heal loop brings its replicas to PostgreSQL's refs\n", gen)
	}
	return w.err
}
