package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/hyperspike/gitdb/internal/adminapi"
	"github.com/hyperspike/gitdb/internal/store"
)

// readOnlySource is what gitdb-admin records as the switch's source: off clears only what it
// turned on, unless --force, so it won't end a forge's maintenance window.
const readOnlySource = "gitdb-admin"

// readOnlyCmd is `gitdb-admin readonly on|off|status`.
func readOnlyCmd(ctx context.Context, args []string, out io.Writer) error {
	if len(args) < 1 || (args[0] != "on" && args[0] != "off" && args[0] != "status") {
		return flag.ErrHelp
	}
	action := args[0]
	fs := flag.NewFlagSet("readonly "+action, flag.ContinueOnError)
	dsn := fs.String("dsn", os.Getenv("GITDB_ADMIN_DSN"), "PostgreSQL DSN of the migrator role")
	reason := fs.String("reason", "", "why, shown in every refusal (required for on)")
	by := fs.String("by", os.Getenv("USER"), "who asked, for the record")
	force := fs.Bool("force", false, "off: clear it whoever turned it on")
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("readonly %s: unexpected %q", action, fs.Arg(0))
	}
	if action == "on" && *reason == "" {
		return errors.New("readonly on: --reason is required")
	}
	pool, err := openDSN(ctx, *dsn)
	if err != nil {
		return err
	}
	defer pool.Close()
	var m adminapi.Instance
	switch action {
	case "status":
		m, err = store.InstanceMode(ctx, pool)
	default:
		m, err = store.SetInstanceReadOnly(ctx, pool, action == "on", *reason, readOnlySource, *by, *force)
	}
	if err != nil {
		return err
	}
	printInstance(out, m)
	if action == "off" && m.ReadOnly {
		return fmt.Errorf("still read-only: %s turned it on; it clears it, or rerun with --force", m.Source)
	}
	return nil
}

func printInstance(out io.Writer, m adminapi.Instance) {
	if !m.ReadOnly {
		fmt.Fprintln(out, "gitdb is writable")
		return
	}
	fmt.Fprintf(out, "gitdb is read-only: %s\n", m.Reason)
	fmt.Fprintf(out, "  turned on by %s (%s) at %s\n", m.SetBy, m.Source, m.Since.UTC().Format(time.RFC3339))
}
