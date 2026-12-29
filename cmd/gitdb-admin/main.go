// Command gitdb-admin is the break-glass tool: bootstrap (design §11.4), the invariant checker
// and migrations.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus"

	"github.com/hyperspike/gitdb/internal/app"
	"github.com/hyperspike/gitdb/internal/config"
	"github.com/hyperspike/gitdb/internal/gitexec"
	"github.com/hyperspike/gitdb/internal/invariant"
	"github.com/hyperspike/gitdb/internal/store"
	"github.com/hyperspike/gitdb/internal/telemetry"
	"github.com/hyperspike/gitdb/internal/transport"
)

const usage = `usage: gitdb-admin <command> [flags]

commands:
  migrate up       apply pending schema migrations (run as the migrator role)
  migrate status   list migrations and whether each is applied
  bootstrap        create the first site admin and print a token for them, once
                   flags: --name <login> (required)  --ttl <duration> (default 90d)
  check            run the invariant checker (run as gitdb_reconciler); exits 1 on a violation
                   flags: --repo <id>  --txn-ttl <duration>
                          --full  also compare each replica's refs with PostgreSQL (I2) and
                                  fetch to prove objects are on a quorum (I1); dials the nodes
                                  with the GITDB_TLS_* settings, like the reconciler
  node drain <id>    stop placing replicas on a node and move its replicas away (it keeps
                     serving them until they are moved)
  node undrain <id>  make a draining node active again
  node dead <id>     mark a node dead now, so its replicas are replaced without waiting for
                     dead_after; a dead node can't be brought back
  node login <id>    make the node's PostgreSQL login (node_<id>, in gitdb_node, no password:
                     it presents a client certificate), or let it log in again, as
                     gitdb_operator; for nodes gitdb-operator doesn't run. Safe to run again.
  restore <org/repo|id>  restore a repo from its backups, as a forward push (run as
                     gitdb_reconciler; the reconciler does the work and needs kek_store and
                     object_store). Shows the plan, then waits for the result.
                     flags: --generation <G> | --time <RFC 3339>  (default: the latest backup)
                            --prune-newer-refs  also delete refs created after the backup
                            --dry-run  only show the plan
                            --no-wait  queue it and exit
                            --timeout <duration>  how long to wait (default 1h)
  pitr-resync        after a point-in-time recovery of PostgreSQL: find replicas holding
                     refs PostgreSQL no longer has and move each such repo forward one
                     generation so they heal to PostgreSQL's refs (docs/ops/pg-pitr.md). Run
                     it with the routers stopped; dials the nodes like check --full.
                     flags: --repo <id>  --dry-run
  principal erase <id>  erase a principal's personal data (design §11.10): the name becomes
                     erased-<id> (and its personal org's), its OIDC identities and credentials
                     are deleted; history keeps only the id. Run as the migrator.
                     flags: --yes (required)
  org erase <org>    erase a tenant: its repos close at once, then the reconciler deletes
                     every replica, releases its pools, deletes its backups and destroys its
                     KEK. Run as the migrator.  flags: --yes (required)  --by <who>
  org erasure <org>  show an erasure's steps against the published windows
  readonly on|off|status  make all of gitdb read-only, for an upgrade or a maintenance window:
                     reads are served; pushes, API writes and the reconciler's loops that
                     change repos stop. off clears only what gitdb-admin turned on (a forge's
                     window ends from the forge). Run as the migrator.
                     flags: --reason <why> (required for on)  --by <who>  --force (off)
  bucket init        set the backup bucket up (design §9.1): versioning, object lock in
                     compliance mode, and a policy letting nodes only put under repos/ and
                     pools/. Uses the GITDB_OBJECT_STORE_* settings or flags; once per bucket.
                     flags: --retention <days, default 30d>  --node-principal <p> (repeatable)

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
	if len(args) >= 1 && args[0] == "pitr-resync" {
		return pitrResync(ctx, args[1:], out)
	}
	if len(args) >= 1 && args[0] == "restore" {
		return restore(ctx, args[1:], out)
	}
	if len(args) >= 1 && args[0] == "node" {
		return nodeCmd(ctx, args[1:], out)
	}
	if len(args) >= 1 && args[0] == "principal" {
		return principalCmd(ctx, args[1:], out)
	}
	if len(args) >= 1 && args[0] == "org" {
		return orgCmd(ctx, args[1:], out)
	}
	if len(args) >= 1 && args[0] == "readonly" {
		return readOnlyCmd(ctx, args[1:], out)
	}
	if len(args) >= 1 && args[0] == "bucket" {
		return bucketCmd(ctx, args[1:], out)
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
	full := fs.Bool("full", false, "also check every replica's refs and objects (I1, I2)")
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
	pool, err := store.Open(ctx, *dsn)
	if err != nil {
		return err
	}
	defer pool.Close()
	env := invariant.Env{DB: pool, TxnTTL: ttl.D(), Repo: *repo}
	if *full {
		nodes, quorum, closeNodes, err := remoteNodes(ctx, *dsn, pool)
		if err != nil {
			return err
		}
		defer closeNodes()
		env.Nodes, env.Quorum = nodes, quorum
	}
	r, err := invariant.Run(ctx, env)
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

// remoteNodes dials every node the way the reconciler does, for check --full,
// and returns the write quorum I1 checks against: write_quorum, as the
// reconciler has it (1 in the single-node profile).
func remoteNodes(ctx context.Context, dsn string, pool *pgxpool.Pool) (invariant.Nodes, int, func(), error) {
	var cfg config.Reconciler
	if err := config.Load("gitdb-admin", &cfg, config.Options{Environ: append(os.Environ(), "GITDB_PG_DSN="+dsn)}); err != nil {
		return nil, 0, nil, err
	}
	promReg := prometheus.NewRegistry()
	rpc := telemetry.NewRPCMetrics(promReg, "client")
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	dialer, err := app.RouterDialer(ctx, cfg.Common, cfg.ControlRPCTimeout.D(), cfg.ReconnectMax.D(), 0, 0, rpc, log, promReg)
	if err != nil {
		return nil, 0, nil, err
	}
	reg := transport.NewRegistry(app.NodeSource(pool), dialer)
	if err := reg.Refresh(ctx); err != nil {
		fmt.Fprintln(os.Stderr, "gitdb-admin: some nodes unreachable (their replicas are skipped):", err)
	}
	scratch, err := os.MkdirTemp("", "gitdb-check-")
	if err != nil {
		_ = reg.Close()
		return nil, 0, nil, err
	}
	// git's HOME, so no user config is read: inside the scratch directory,
	// removed with it.
	git, err := gitexec.New(ctx, gitexec.Options{Home: filepath.Join(scratch, ".home")})
	if err != nil {
		_ = reg.Close()
		_ = os.RemoveAll(scratch)
		return nil, 0, nil, err
	}
	return invariant.Remote{Nodes: reg, Git: git, Scratch: scratch}, cfg.WriteQuorum, func() {
		_ = reg.Close()
		_ = os.RemoveAll(scratch)
	}, nil
}

// nodeCmd is `gitdb-admin node drain|undrain|dead|login <id>` (M2.L1).
func nodeCmd(ctx context.Context, args []string, out io.Writer) error {
	if len(args) < 2 {
		return flag.ErrHelp
	}
	action, id := args[0], args[1]
	fs := flag.NewFlagSet("node", flag.ContinueOnError)
	dsn := fs.String("dsn", os.Getenv("GITDB_ADMIN_DSN"), "PostgreSQL DSN: the migrator, or gitdb_operator")
	if err := fs.Parse(args[2:]); err != nil {
		return err
	}
	if *dsn == "" {
		return errors.New("--dsn or GITDB_ADMIN_DSN is required")
	}
	if action == "login" {
		created, err := store.EnsureNodeLoginDSN(ctx, *dsn, id)
		if err != nil {
			return err
		}
		what := "logs in"
		if created {
			what = "created"
		}
		_, err = fmt.Fprintf(out, "node %s: login %s %s\n", id, store.NodeLogin(id), what)
		return err
	}
	prev, err := store.SetNodeState(ctx, *dsn, id, action)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(out, "node %s: %s -> %s\n", id, prev, map[string]string{"drain": "draining", "undrain": "active", "dead": "dead"}[action])
	return err
}
