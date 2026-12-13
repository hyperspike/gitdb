package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/hyperspike/gitdb/internal/store"
	"github.com/hyperspike/gitdb/internal/transport"
)

// restore is gitdb-admin restore (M4.B2): plan, confirm the newer refs, queue, wait.
func restore(ctx context.Context, args []string, out io.Writer) error {
	fs := flag.NewFlagSet("restore", flag.ContinueOnError)
	dsn := fs.String("dsn", os.Getenv("GITDB_ADMIN_DSN"), "PostgreSQL DSN (gitdb_reconciler)")
	gen := fs.Int64("generation", 0, "restore the latest backup at or before this generation")
	at := fs.String("time", "", "restore the latest backup at or before this time (RFC 3339)")
	prune := fs.Bool("prune-newer-refs", false, "also delete refs created after the backup")
	rebuild := fs.Bool("rebuild", false, "every replica is lost: rebuild them from the backup chain")
	dry := fs.Bool("dry-run", false, "only show the plan")
	noWait := fs.Bool("no-wait", false, "queue the restore and exit")
	timeout := fs.Duration("timeout", time.Hour, "how long to wait for the result")
	by := fs.String("by", os.Getenv("USER"), "who asks (recorded on the job)")
	// The repo may come before the flags or after them.
	var repoArg string
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		repoArg, args = args[0], args[1:]
	}
	if err := fs.Parse(args); err != nil {
		return err
	}
	if repoArg == "" && fs.NArg() == 1 {
		repoArg = fs.Arg(0)
	}
	if repoArg == "" || (*gen != 0 && *at != "") {
		return flag.ErrHelp
	}
	if *dsn == "" {
		return errors.New("no database: set --dsn or GITDB_ADMIN_DSN")
	}
	pool, err := store.Open(ctx, *dsn)
	if err != nil {
		return err
	}
	defer pool.Close()
	rs := store.ReconcilerStore{Pool: pool}
	repo, err := rs.FindRepo(ctx, repoArg)
	if err != nil {
		return err
	}
	target := transport.Generation(*gen)
	if *at != "" {
		t, err := time.Parse(time.RFC3339, *at)
		if err != nil {
			return fmt.Errorf("--time: %w", err)
		}
		if target, err = rs.GenerationAt(ctx, repo, t); err != nil {
			return err
		}
		if target == 0 {
			return fmt.Errorf("repo %s had no pushes by %s", repoArg, t.Format(time.RFC3339))
		}
	}
	p, err := rs.PlanRestore(ctx, repo, target, *prune)
	if err != nil {
		return err
	}
	w := &errWriter{w: out}
	w.printf("repo %s (id %d) is at generation %d\n", repoArg, p.Repo, p.Generation)
	w.printf("restoring the backup of generation %d, taken %s", p.BackupGeneration, p.BackupTaken.UTC().Format(time.RFC3339))
	if p.BackupGeneration != p.Target {
		w.printf(" (the latest at or before generation %d)", p.Target)
	}
	w.printf("\n")
	for _, c := range p.Changes {
		switch {
		case c.Old == "":
			w.printf("  create %s %s\n", c.Name, short(c.New))
		case c.New == "":
			w.printf("  delete %s (was %s)\n", c.Name, short(c.Old))
		default:
			w.printf("  update %s %s -> %s\n", c.Name, short(c.Old), short(c.New))
		}
	}
	if len(p.Newer) > 0 && !*prune {
		for _, n := range p.Newer {
			w.printf("  keep?  %s (created after the backup)\n", n)
		}
	}
	if w.err != nil {
		return w.err
	}
	if len(p.Newer) > 0 && !*prune {
		return fmt.Errorf("the restore would delete %d ref(s) created after the backup; rerun with --prune-newer-refs to go ahead",
			len(p.Newer))
	}
	if *rebuild {
		w.printf("rebuilding the replicas from the backup chain; pushes after generation %d are lost (ref_log names them)\n",
			p.BackupGeneration)
	} else if len(p.Changes) == 0 {
		w.printf("nothing to do: the refs are those of the backup\n")
		return w.err
	}
	if *dry {
		return nil
	}
	id, err := rs.RequestRestore(ctx, p, *prune, *rebuild, *by)
	if err != nil {
		return err
	}
	w.printf("queued restore job %d\n", id)
	if *noWait {
		return w.err
	}
	wctx, cancel := context.WithTimeout(ctx, *timeout)
	defer cancel()
	for {
		st, err := rs.RestoreJobStatus(wctx, id)
		if err != nil {
			return err
		}
		switch st.State {
		case "done":
			w.printf("restored: the repo is at generation %d\n", st.Generation)
			return w.err
		case "failed":
			return fmt.Errorf("restore job %d failed after %d attempt(s): %s", id, st.Attempts, st.Error)
		}
		select {
		case <-wctx.Done():
			return fmt.Errorf("restore job %d is still %s; check again later", id, st.State)
		case <-time.After(time.Second):
		}
	}
}

func short(oid string) string { return oid[:min(len(oid), 12)] }

type errWriter struct {
	w   io.Writer
	err error
}

func (e *errWriter) printf(format string, args ...any) {
	if e.err == nil {
		_, e.err = fmt.Fprintf(e.w, format, args...)
	}
}
