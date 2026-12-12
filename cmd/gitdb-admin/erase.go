package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/hyperspike/gitdb/internal/store"
)

// Published bounds (design §11.10), for the erasure report.
const (
	liveWindow        = 7 * 24 * time.Hour
	pgBackupRetention = 30 * 24 * time.Hour
)

// principalCmd is `gitdb-admin principal erase <id>`.
func principalCmd(ctx context.Context, args []string, out io.Writer) error {
	if len(args) < 2 || args[0] != "erase" {
		return flag.ErrHelp
	}
	id, err := strconv.ParseInt(args[1], 10, 64)
	if err != nil || id <= 0 {
		return fmt.Errorf("principal id %q: want a positive integer", args[1])
	}
	fs := flag.NewFlagSet("principal erase", flag.ContinueOnError)
	dsn := fs.String("dsn", os.Getenv("GITDB_ADMIN_DSN"), "PostgreSQL DSN of the migrator role")
	yes := fs.Bool("yes", false, "confirm: erasure can't be undone")
	if err := fs.Parse(args[2:]); err != nil {
		return err
	}
	if !*yes {
		return errors.New("erasing a principal can't be undone: rerun with --yes")
	}
	pool, err := openDSN(ctx, *dsn)
	if err != nil {
		return err
	}
	defer pool.Close()
	if err := store.ErasePrincipal(ctx, pool, id); err != nil {
		return err
	}
	_, err = fmt.Fprintf(out, "principal %d erased: now erased-%d, identities and credentials deleted\n", id, id)
	return err
}

// orgCmd is `gitdb-admin org erase <org>` and `gitdb-admin org erasure <org>`.
func orgCmd(ctx context.Context, args []string, out io.Writer) error {
	if len(args) < 2 || (args[0] != "erase" && args[0] != "erasure") {
		return flag.ErrHelp
	}
	action, org := args[0], args[1]
	fs := flag.NewFlagSet("org "+action, flag.ContinueOnError)
	dsn := fs.String("dsn", os.Getenv("GITDB_ADMIN_DSN"), "PostgreSQL DSN of the migrator role")
	yes := fs.Bool("yes", false, "confirm: erasure can't be undone")
	by := fs.String("by", os.Getenv("USER"), "who asked, for the record")
	if err := fs.Parse(args[2:]); err != nil {
		return err
	}
	pool, err := openDSN(ctx, *dsn)
	if err != nil {
		return err
	}
	defer pool.Close()
	if action == "erase" {
		if !*yes {
			return fmt.Errorf("erasing org %s deletes all its repos and destroys its backup key; it can't be undone: rerun with --yes", org)
		}
		if *by == "" {
			return errors.New("--by is required")
		}
		id, err := store.RequestOrgErasure(ctx, pool, org, *by)
		if err != nil {
			return err
		}
		_, err = fmt.Fprintf(out, "org %s (%d): repos closed; the reconciler erases the rest. Follow it with: gitdb-admin org erasure %d\n", org, id, id)
		return err
	}
	r, err := store.OrgErasure(ctx, pool, org)
	if err != nil {
		return err
	}
	return printErasure(out, r)
}

func printErasure(out io.Writer, r store.ErasureReport) error {
	w := &errWriter{w: out}
	w.printf("org %d: erasure requested by %s at %s\n", r.Org, r.RequestedBy, r.RequestedAt.UTC().Format(time.RFC3339))
	step := func(name string, at *time.Time, bound time.Duration) {
		switch {
		case at == nil:
			w.printf("  %-18s pending (due by %s)\n", name, r.RequestedAt.Add(bound).UTC().Format(time.RFC3339))
		case at.Sub(r.RequestedAt) > bound:
			w.printf("  %-18s %s  after %s: LATE (bound %s)\n", name, at.UTC().Format(time.RFC3339), at.Sub(r.RequestedAt).Round(time.Second), bound)
		default:
			w.printf("  %-18s %s  after %s\n", name, at.UTC().Format(time.RFC3339), at.Sub(r.RequestedAt).Round(time.Second))
		}
	}
	step("repos closed", r.ReposClosed, liveWindow)
	step("replicas purged", r.ReplicasPurged, liveWindow)
	step("pools released", r.PoolsReleased, liveWindow)
	step("backups dropped", r.BackupsDropped, liveWindow)
	step("KEK destroyed", r.KEKDestroyed, liveWindow)
	step("completed", r.Completed, liveWindow)
	w.printf("  %-18s by %s (pg_backup_retention), plus any KMS pending-deletion window for the KEK\n",
		"PG backups gone", r.RequestedAt.Add(pgBackupRetention).UTC().Format(time.RFC3339))
	if r.LastError != "" {
		w.printf("  last error: %s\n", r.LastError)
	}
	return w.err
}

func openDSN(ctx context.Context, dsn string) (*pgxpool.Pool, error) {
	if dsn == "" {
		return nil, errors.New("--dsn or GITDB_ADMIN_DSN is required")
	}
	return store.Open(ctx, dsn)
}
