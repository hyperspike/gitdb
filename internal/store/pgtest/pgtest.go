// Package pgtest runs PostgreSQL for tests: one container per test package, migrated once into
// a template database, and a fresh database cloned from it for each test (plan M0.10).
//
// Service roles get the password "test" so tests can connect as gitdb_router, gitdb_reconciler
// or a per-node login and exercise row-level security as the real session user.
package pgtest

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/modules/postgres"
	"github.com/testcontainers/testcontainers-go/wait"

	"github.com/hyperspike/gitdb/internal/store"
)

// DefaultImage is the PostgreSQL image tests use unless GITDB_TEST_PG_IMAGE overrides it.
const DefaultImage = "postgres:17-alpine"

// Password is the password of every role in a test server.
const Password = "test"

const template = "gitdb_template"

// Roles that get a test password.
var serviceRoles = []string{"gitdb_migrator", "gitdb_router", "gitdb_reconciler", "gitdb_backup", "gitdb_operator"}

// Server is a PostgreSQL server holding a migrated template database: a container of its
// own (Start), or a server the caller runs (Connect).
type Server struct {
	ctr      *postgres.PostgresContainer
	base     *url.URL // superuser DSN, database "postgres"
	admin    *pgxpool.Pool
	seq      atomic.Int64
	template string
	prefix   string // of the per-test databases
	made     bool   // the template was created
}

// Image returns the image from GITDB_TEST_PG_IMAGE, or DefaultImage.
func Image() string {
	if v := os.Getenv("GITDB_TEST_PG_IMAGE"); v != "" {
		return v
	}
	return DefaultImage
}

// Start runs a container from image, migrates the template database and sets role passwords.
func Start(ctx context.Context, image string) (_ *Server, err error) {
	ctr, err := postgres.Run(ctx, image,
		postgres.WithDatabase("postgres"),
		postgres.WithUsername("postgres"),
		postgres.WithPassword(Password),
		testcontainers.WithCmdArgs("-c", "synchronous_commit=on", "-c", "fsync=off"),
		testcontainers.WithWaitStrategy(
			wait.ForLog("database system is ready to accept connections").
				WithOccurrence(2).WithStartupTimeout(2*time.Minute)),
	)
	if err != nil {
		return nil, fmt.Errorf("pgtest: start %s: %w", image, err)
	}
	s := &Server{ctr: ctr, template: template, prefix: "t"}
	defer func() {
		if err != nil {
			s.Close()
		}
	}()
	dsn, err := ctr.ConnectionString(ctx, "sslmode=disable")
	if err != nil {
		return nil, err
	}
	return s, s.setup(ctx, dsn)
}

// Connect uses a PostgreSQL server the caller runs (16 or later), given a superuser DSN: it
// migrates a template database of its own into it and sets the service roles' passwords to
// Password. gitdb's roles are cluster-wide, so the server should be one the tests own. Close
// drops the template; each test's database is dropped when the test ends.
func Connect(ctx context.Context, superDSN string) (_ *Server, err error) {
	sfx := fmt.Sprintf("%d_%d", os.Getpid(), time.Now().UnixNano()%1e9)
	s := &Server{template: "gitdb_template_" + sfx, prefix: "gitdb_" + sfx + "_"}
	defer func() {
		if err != nil {
			s.Close()
		}
	}()
	return s, s.setup(ctx, superDSN)
}

func (s *Server) setup(ctx context.Context, dsn string) (err error) {
	if s.base, err = url.Parse(dsn); err != nil {
		return err
	}
	if s.admin, err = pgxpool.New(ctx, dsn); err != nil {
		return err
	}
	if _, err = s.admin.Exec(ctx, "CREATE DATABASE "+s.template); err != nil {
		return err
	}
	s.made = true
	if _, err = store.Migrate(ctx, s.dsn(s.template, s.base.User.Username())); err != nil {
		return err
	}
	for _, r := range serviceRoles {
		if _, err = s.admin.Exec(ctx, fmt.Sprintf("ALTER ROLE %s PASSWORD '%s'", r, Password)); err != nil {
			return err
		}
	}
	return nil
}

// Close stops the container, or drops the template from a caller's server.
func (s *Server) Close() {
	if s.admin != nil {
		if s.ctr == nil && s.made {
			_, _ = s.admin.Exec(context.Background(), fmt.Sprintf("DROP DATABASE IF EXISTS %s WITH (FORCE)", s.template))
		}
		s.admin.Close()
	}
	if s.ctr != nil {
		_ = testcontainers.TerminateContainer(s.ctr)
	}
}

// dsn is a DSN for db as user. The superuser keeps the caller's password; every other role
// has Password.
func (s *Server) dsn(db, user string) string {
	u := *s.base
	u.Path = "/" + db
	if user != s.base.User.Username() {
		u.User = url.UserPassword(user, Password)
	}
	return u.String()
}

// DB is a fresh, migrated database for one test.
type DB struct {
	Name   string
	server *Server
	// Super is a superuser pool. Superusers bypass RLS, so tests seed data through it.
	Super *pgxpool.Pool
}

// NewDB clones the template into a new database, dropped when the test ends.
func (s *Server) NewDB(t testing.TB) *DB {
	t.Helper()
	ctx := context.Background()
	name := fmt.Sprintf("%s%d_%s", s.prefix, s.seq.Add(1), sanitize(t.Name()))
	if _, err := s.admin.Exec(ctx, fmt.Sprintf("CREATE DATABASE %s TEMPLATE %s", name, s.template)); err != nil {
		t.Fatalf("pgtest: create database: %v", err)
	}
	db := &DB{Name: name, server: s}
	db.Super = db.Pool(t, s.base.User.Username())
	t.Cleanup(func() {
		db.Super.Close()
		_, _ = s.admin.Exec(ctx, fmt.Sprintf("DROP DATABASE IF EXISTS %s WITH (FORCE)", name))
	})
	return db
}

// NewEmptyDB creates a database with no schema, for tests that migrate it themselves. It is
// dropped when the test ends.
func (s *Server) NewEmptyDB(t testing.TB) *DB {
	t.Helper()
	ctx := context.Background()
	name := fmt.Sprintf("%s%d_%s", s.prefix, s.seq.Add(1), sanitize(t.Name()))
	if _, err := s.admin.Exec(ctx, "CREATE DATABASE "+name); err != nil {
		t.Fatalf("pgtest: create database: %v", err)
	}
	db := &DB{Name: name, server: s}
	db.Super = db.Pool(t, s.base.User.Username())
	t.Cleanup(func() {
		db.Super.Close()
		_, _ = s.admin.Exec(ctx, fmt.Sprintf("DROP DATABASE IF EXISTS %s WITH (FORCE)", name))
	})
	return db
}

// DSN returns a DSN for this database as the given role.
func (db *DB) DSN(user string) string { return db.server.dsn(db.Name, user) }

// Pool opens a pool as the given role, closed when the test ends.
func (db *DB) Pool(t testing.TB, user string) *pgxpool.Pool {
	t.Helper()
	p, err := pgxpool.New(context.Background(), db.DSN(user))
	if err != nil {
		t.Fatalf("pgtest: connect as %s: %v", user, err)
	}
	t.Cleanup(p.Close)
	return p
}

// Conn opens a single connection as the given role, closed when the test ends.
func (db *DB) Conn(t testing.TB, user string) *pgx.Conn {
	t.Helper()
	c, err := pgx.Connect(context.Background(), db.DSN(user))
	if err != nil {
		t.Fatalf("pgtest: connect as %s: %v", user, err)
	}
	t.Cleanup(func() { _ = c.Close(context.Background()) })
	return c
}

// CreateNodeLogin creates the per-node login node_<id> in gitdb_node (design §11.7). Roles are
// cluster-wide, so it is a no-op if the login already exists, including when another test on
// the same server creates it at the same moment (CREATE ROLE then fails with a unique
// violation on pg_authid, which IF NOT EXISTS can't prevent).
func (db *DB) CreateNodeLogin(t testing.TB, nodeID string) string {
	t.Helper()
	role := "node_" + nodeID
	_, err := db.Super.Exec(context.Background(), fmt.Sprintf(`DO $$ BEGIN
		IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = '%[1]s') THEN
			CREATE ROLE %[1]s LOGIN PASSWORD '%[2]s' IN ROLE gitdb_node;
		END IF;
		EXCEPTION WHEN duplicate_object OR unique_violation THEN NULL;
		END $$`, role, Password))
	if err != nil {
		t.Fatalf("pgtest: create node login: %v", err)
	}
	return role
}

func sanitize(name string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(name) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
		if b.Len() >= 40 {
			break
		}
	}
	return b.String()
}

// RunMain starts one server for a test package, runs its tests and stops the server. Use it
// from TestMain: `os.Exit(pgtest.RunMain(m, &srv))`.
func RunMain(m *testing.M, srv **Server) int {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	s, err := Start(ctx, Image())
	cancel()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	defer s.Close()
	*srv = s
	return m.Run()
}
