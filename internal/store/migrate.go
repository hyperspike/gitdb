package store

import (
	"context"
	"database/sql"
	"embed"
	"fmt"
	"io/fs"
	"log/slog"

	"github.com/jackc/pgx/v5"
	_ "github.com/jackc/pgx/v5/stdlib" // registers the "pgx" database/sql driver for goose
	"github.com/pressly/goose/v3"
	"github.com/pressly/goose/v3/lock"
)

// SchemaVersion is the schema version this build knows: the number of the newest migration.
// A test checks it against the embedded migrations.
const SchemaVersion = 20

//go:embed migrations/*.sql
var migrationsFS embed.FS

// Migrations returns the embedded, forward-only migrations (plan §3).
func Migrations() fs.FS {
	sub, err := fs.Sub(migrationsFS, "migrations")
	if err != nil {
		panic(err) // the embed pattern guarantees the directory exists
	}
	return sub
}

// MigrationStatus is one migration and whether it has been applied.
type MigrationStatus struct {
	Version int64
	Path    string
	Applied bool
}

func newProvider(db *sql.DB) (*goose.Provider, error) {
	locker, err := lock.NewPostgresSessionLocker()
	if err != nil {
		return nil, err
	}
	return goose.NewProvider(goose.DialectPostgres, db, Migrations(), goose.WithSessionLocker(locker))
}

// Migrate applies every pending migration. It must run as the migrator (see
// migrations/0001_init.sql). Concurrent callers serialize on a PostgreSQL advisory lock.
func Migrate(ctx context.Context, dsn string) (applied []int64, err error) {
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		return nil, err
	}
	defer closeAndJoin(db, &err)
	p, err := newProvider(db)
	if err != nil {
		return nil, err
	}
	res, err := p.Up(ctx)
	if err != nil {
		return nil, fmt.Errorf("migrate: %w", err)
	}
	for _, r := range res {
		applied = append(applied, r.Source.Version)
	}
	return applied, nil
}

// MigrateTo applies pending migrations up to and including version, for tests of a
// migration's backfill.
func MigrateTo(ctx context.Context, dsn string, version int64) (err error) {
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		return err
	}
	defer closeAndJoin(db, &err)
	p, err := newProvider(db)
	if err != nil {
		return err
	}
	if _, err := p.UpTo(ctx, version); err != nil {
		return fmt.Errorf("migrate: %w", err)
	}
	return nil
}

// Status lists every known migration and whether it has been applied.
func Status(ctx context.Context, dsn string) (st []MigrationStatus, err error) {
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		return nil, err
	}
	defer closeAndJoin(db, &err)
	p, err := newProvider(db)
	if err != nil {
		return nil, err
	}
	res, err := p.Status(ctx)
	if err != nil {
		return nil, err
	}
	for _, r := range res {
		st = append(st, MigrationStatus{
			Version: r.Source.Version,
			Path:    r.Source.Path,
			Applied: r.State == goose.StateApplied,
		})
	}
	return st, nil
}

// ErrSchemaTooNew means the database was migrated by a newer release than this binary.
type ErrSchemaTooNew struct{ DB, Known int }

func (e *ErrSchemaTooNew) Error() string {
	return fmt.Sprintf("database schema version %d is newer than this build knows (%d): upgrade the binary", e.DB, e.Known)
}

// Querier is the subset of pgx used to read the schema version; *pgxpool.Pool and pgx.Tx
// satisfy it.
type Querier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// CheckSchema refuses a schema newer than this build can run against and warns about an older
// one, as each service does at startup (plan M0.4). A newer schema is fine when its
// min_binary (migration 0020) is at most SchemaVersion: upgrades migrate before the rollout
// (plan §8), so the previous release must keep starting against the new schema. An older
// schema is allowed too, so a binary may also start before the migration runs.
func CheckSchema(ctx context.Context, q Querier, log *slog.Logger) (int, error) {
	var (
		v      int
		minBin *int
	)
	// to_jsonb so the read works before migration 0020 adds min_binary.
	if err := q.QueryRow(ctx, "SELECT version, (to_jsonb(s) ->> 'min_binary')::int FROM gitdb.schema_version s").Scan(&v, &minBin); err != nil {
		return 0, fmt.Errorf("read schema version (has `gitdb-admin migrate up` run?): %w", err)
	}
	switch {
	case v > SchemaVersion && (minBin == nil || *minBin > SchemaVersion):
		return v, &ErrSchemaTooNew{DB: v, Known: SchemaVersion}
	case v > SchemaVersion:
		log.InfoContext(ctx, "database schema is newer than this build and compatible with it; finish the rollout",
			"schema_version", v, "known_version", SchemaVersion, "min_binary", *minBin)
	case v < SchemaVersion:
		log.WarnContext(ctx, "database schema is older than this build; run `gitdb-admin migrate up`",
			"schema_version", v, "known_version", SchemaVersion)
	}
	return v, nil
}

func closeAndJoin(db *sql.DB, err *error) {
	if cerr := db.Close(); cerr != nil && *err == nil {
		*err = cerr
	}
}
