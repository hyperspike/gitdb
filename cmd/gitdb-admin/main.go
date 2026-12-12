// Command gitdb-admin is the break-glass tool: bootstrap (design §11.4), the invariant checker
// and migrations.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"

	"github.com/hyperspike/gitdb/internal/config"
	"github.com/hyperspike/gitdb/internal/invariant"
	"github.com/hyperspike/gitdb/internal/store"
)

const usage = `usage: gitdb-admin <command> [flags]

commands:
  migrate up       apply pending schema migrations (run as the migrator role)
  migrate status   list migrations and whether each is applied
  bootstrap        create the first site admin and print a token for them, once
                   flags: --name <login> (required)  --ttl <duration> (default 90d)
  check            run the invariant checker (run as gitdb_reconciler); exits 1 on a violation
                   flags: --repo <id>  --txn-ttl <duration>  --full (object walk, from M1)

The database is given by --dsn or GITDB_ADMIN_DSN.
`

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	err := run(ctx, os.Args[1:], os.Stdout)
	stop()
	if errors.Is(err, flag.ErrHelp) {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "gitdb-admin:", err)
		os.Exit(1)
	}
}

// errViolations makes main exit 1 after printing a report with violations.
var errViolations = errors.New("invariant violations found")

func run(ctx context.Context, args []string, out io.Writer) error {
	if len(args) >= 1 && args[0] == "check" {
		return check(ctx, args[1:], out)
	}
	if len(args) >= 1 && args[0] == "bootstrap" {
		return bootstrap(ctx, args[1:], out)
	}
	if len(args) < 2 || args[0] != "migrate" {
		return flag.ErrHelp
	}
	fs := flag.NewFlagSet("migrate", flag.ContinueOnError)
	dsn := fs.String("dsn", os.Getenv("GITDB_ADMIN_DSN"), "PostgreSQL DSN of the migrator role")
	if err := fs.Parse(args[2:]); err != nil {
		return err
	}
	if *dsn == "" {
		return errors.New("no database: set --dsn or GITDB_ADMIN_DSN")
	}
	switch args[1] {
	case "up":
		applied, err := store.Migrate(ctx, *dsn)
		if err != nil {
			return err
		}
		if len(applied) == 0 {
			_, err = fmt.Fprintf(out, "schema is up to date (version %d)\n", store.SchemaVersion)
			return err
		}
		for _, v := range applied {
			if _, err := fmt.Fprintf(out, "applied %04d\n", v); err != nil {
				return err
			}
		}
		return nil
	case "status":
		st, err := store.Status(ctx, *dsn)
		if err != nil {
			return err
		}
		for _, m := range st {
			state := "pending"
			if m.Applied {
				state = "applied"
			}
			if _, err := fmt.Fprintf(out, "%04d  %-8s %s\n", m.Version, state, m.Path); err != nil {
				return err
			}
		}
		return nil
	default:
		return flag.ErrHelp
	}
}

func check(ctx context.Context, args []string, out io.Writer) error {
	fs := flag.NewFlagSet("check", flag.ContinueOnError)
	dsn := fs.String("dsn", os.Getenv("GITDB_ADMIN_DSN"), "PostgreSQL DSN (gitdb_reconciler)")
	repo := fs.Int64("repo", 0, "check only this repo id")
	full := fs.Bool("full", false, "also walk objects on every replica (I1; from M1)")
	ttl, _ := config.ParseDuration(config.Defaults["txn_ttl"])
	fs.Func("txn-ttl", "transactions open longer than this are stuck (default "+ttl.String()+")", func(s string) error {
		v, err := config.ParseDuration(s)
		ttl = v
		return err
	})
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *dsn == "" {
		return errors.New("no database: set --dsn or GITDB_ADMIN_DSN")
	}
	if *full {
		return errors.New("check --full needs nodes holding real repos, which arrive in M1")
	}
	pool, err := store.Open(ctx, *dsn)
	if err != nil {
		return err
	}
	defer pool.Close()
	r, err := invariant.Run(ctx, invariant.Env{DB: pool, TxnTTL: ttl.D(), Repo: *repo})
	if err != nil {
		return err
	}
	if _, err := fmt.Fprintln(out, r); err != nil {
		return err
	}
	if !r.OK() {
		return errViolations
	}
	return nil
}

func bootstrap(ctx context.Context, args []string, out io.Writer) error {
	fs := flag.NewFlagSet("bootstrap", flag.ContinueOnError)
	dsn := fs.String("dsn", os.Getenv("GITDB_ADMIN_DSN"), "PostgreSQL DSN of the migrator role")
	name := fs.String("name", "", "login of the first site admin")
	ttl, _ := config.ParseDuration("90d")
	fs.Func("ttl", "token lifetime (default 90d)", func(s string) error {
		v, err := config.ParseDuration(s)
		ttl = v
		return err
	})
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *dsn == "" {
		return errors.New("no database: set --dsn or GITDB_ADMIN_DSN")
	}
	if *name == "" {
		return errors.New("bootstrap needs --name")
	}
	tok, err := store.Bootstrap(ctx, *dsn, *name, ttl.D())
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(out, "created site admin %q. Their token, shown only now:\n\n%s\n", *name, tok)
	return err
}
