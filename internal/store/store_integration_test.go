//go:build integration

package store_test

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/hyperspike/gitdb/internal/store"
	"github.com/hyperspike/gitdb/internal/store/pgtest"
)

var update = flag.Bool("update", false, "rewrite golden files")

var srv *pgtest.Server

func TestMain(m *testing.M) { os.Exit(pgtest.RunMain(m, &srv)) }

// Tables fenced by org (design §11.7), and the per-node fenced cluster tables.
var (
	orgFenced = []string{"repos", "refs", "ref_log", "txns", "backups", "ref_rules", "secret_findings", "audit_log"}
	// The secret-scan tables (M3.A3) are fenced too, but the router only inserts into the
	// queue and only reads and consumes approvals, so the read/write matrix above doesn't fit;
	// TestPolicySnapshot pins their policies.
	rlsTables = append(append([]string{}, orgFenced...), "replicas", "nodes",
		"secret_scan_queue", "secret_scan_baselines", "secret_bypass_approvals", "backup_jobs", "org_keks", "restore_jobs", "org_erasures",
		// The router only reads repo_redirects (M5.M1); renames write it through a function.
		"repo_redirects",
		// The router inserts any org's git access records and reads its own org's (M5.E2).
		"git_access")
	// Tables with an org_id column that are identity tables, readable by the router only
	// through SECURITY DEFINER functions, so not fenced.
	orgIDNotFenced = map[string]bool{"teams": true, "grants": true, "org_members": true}
)

var nullLog = slog.New(slog.NewTextHandler(io.Discard, nil))

func ctx(t *testing.T) context.Context {
	c, cancel := context.WithTimeout(context.Background(), time.Minute)
	t.Cleanup(cancel)
	return c
}

// M0.4 done-when: migrations apply to an empty PostgreSQL 16 and 17; 18 since.
func TestMigrateSupportedVersions(t *testing.T) {
	for _, image := range []string{"postgres:16-alpine", "postgres:17-alpine", "postgres:18-alpine"} {
		t.Run(image, func(t *testing.T) {
			t.Parallel()
			s, err := pgtest.Start(ctx(t), image)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(s.Close)
			db := s.NewDB(t)
			// Migrating again is a no-op.
			applied, err := store.Migrate(ctx(t), db.DSN("postgres"))
			if err != nil || len(applied) != 0 {
				t.Fatalf("second migrate: applied %v, err %v", applied, err)
			}
			st, err := store.Status(ctx(t), db.DSN("postgres"))
			if err != nil {
				t.Fatal(err)
			}
			for _, m := range st {
				if !m.Applied {
					t.Errorf("migration %d not applied", m.Version)
				}
			}
			// Every service role can read the schema version.
			for _, role := range []string{"gitdb_router", "gitdb_reconciler", "gitdb_backup"} {
				v, err := store.CheckSchema(ctx(t), db.Pool(t, role), nullLog)
				if err != nil || v != store.SchemaVersion {
					t.Errorf("%s: CheckSchema = %d, %v", role, v, err)
				}
			}
		})
	}
}

func TestCheckSchemaRefusesNewer(t *testing.T) {
	db := srv.NewDB(t)
	// One migration ahead, still runnable by this build (min_binary): accepted, as during a
	// rolling upgrade after `migrate up` (plan §8).
	if _, err := db.Super.Exec(ctx(t), "UPDATE gitdb.schema_version SET version = $1", store.SchemaVersion+1); err != nil {
		t.Fatal(err)
	}
	if v, err := store.CheckSchema(ctx(t), db.Super, nullLog); err != nil || v != store.SchemaVersion+1 {
		t.Fatalf("CheckSchema = %d, %v; want a compatible newer schema accepted", v, err)
	}
	if _, err := db.Super.Exec(ctx(t), "UPDATE gitdb.schema_version SET min_binary = $1", store.SchemaVersion+1); err != nil {
		t.Fatal(err)
	}
	_, err := store.CheckSchema(ctx(t), db.Super, nullLog)
	var tooNew *store.ErrSchemaTooNew
	if !errors.As(err, &tooNew) {
		t.Fatalf("CheckSchema = %v, want ErrSchemaTooNew", err)
	}
}

// CI check (design §11.7): RLS is enabled and forced on every fenced table, and every table
// with an org_id column is either fenced or explicitly an identity table.
func TestRowLevelSecurityFlags(t *testing.T) {
	db := srv.NewDB(t)
	rows, err := db.Super.Query(ctx(t), `
		SELECT c.relname, c.relrowsecurity, c.relforcerowsecurity,
		       EXISTS (SELECT 1 FROM pg_attribute a
		                WHERE a.attrelid = c.oid AND a.attname = 'org_id' AND NOT a.attisdropped)
		  FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
		 WHERE n.nspname = 'public' AND c.relkind = 'r' AND c.relname <> 'goose_db_version'`)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]bool{}
	for _, tbl := range rlsTables {
		want[tbl] = true
	}
	seen := map[string]bool{}
	for rows.Next() {
		var name string
		var rls, force, hasOrg bool
		if err := rows.Scan(&name, &rls, &force, &hasOrg); err != nil {
			t.Fatal(err)
		}
		seen[name] = true
		switch {
		case want[name] && (!rls || !force):
			t.Errorf("%s: relrowsecurity=%v relforcerowsecurity=%v, want both", name, rls, force)
		case !want[name] && hasOrg && !orgIDNotFenced[name]:
			t.Errorf("%s has org_id but no org fence: fence it or list it as an identity table", name)
		case !want[name] && rls:
			t.Errorf("%s has RLS enabled but isn't listed in rlsTables", name)
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	for tbl := range want {
		if !seen[tbl] {
			t.Errorf("fenced table %s doesn't exist", tbl)
		}
	}
}

// CI check (design §11.7): pg_policies matches the committed snapshot. Run with -update after
// a deliberate policy change, and review the diff.
func TestPolicySnapshot(t *testing.T) {
	db := srv.NewDB(t)
	rows, err := db.Super.Query(ctx(t), `
		SELECT schemaname, tablename, policyname, permissive, roles::text, cmd,
		       coalesce(qual, ''), coalesce(with_check, '')
		  FROM pg_policies ORDER BY schemaname, tablename, policyname`)
	if err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	for rows.Next() {
		var schema, table, name, permissive, roles, cmd, qual, check string
		if err := rows.Scan(&schema, &table, &name, &permissive, &roles, &cmd, &qual, &check); err != nil {
			t.Fatal(err)
		}
		fmt.Fprintf(&b, "%s.%s %s %s %s %s\n  using: %s\n  check: %s\n", schema, table, name, permissive, cmd, roles, qual, check)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	golden := filepath.Join("testdata", "policies.golden")
	if *update {
		if err := os.WriteFile(golden, []byte(b.String()), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(golden)
	if err != nil {
		t.Fatalf("%v (run with -update to create it)", err)
	}
	if got := b.String(); got != string(want) {
		t.Errorf("pg_policies differs from %s; if the change is deliberate, run with -update and review the diff.\ngot:\n%s", golden, got)
	}
}

type seed struct {
	orgA, orgB         int64
	repoA, repoB       int64
	alice, bob, carol  int64 // users
	team               int64 // team in org A, carol is a member
	tokAlice           int64
	tokNarrow, tokCap  int64 // alice: scoped to repoB only; capped at read
	tokRevoked, tokOld int64
	tokBob             int64
}

func seedData(t *testing.T, db *pgtest.DB) seed {
	t.Helper()
	var s seed
	q := func(dst *int64, sql string, args ...any) {
		t.Helper()
		if err := db.Super.QueryRow(ctx(t), sql, args...).Scan(dst); err != nil {
			t.Fatalf("seed %q: %v", sql, err)
		}
	}
	q(&s.orgA, `INSERT INTO orgs (name) VALUES ('a') RETURNING id`)
	q(&s.orgB, `INSERT INTO orgs (name) VALUES ('b') RETURNING id`)
	q(&s.repoA, `INSERT INTO repos (org_id, path) VALUES ($1, 'a/one') RETURNING id`, s.orgA)
	q(&s.repoB, `INSERT INTO repos (org_id, path, public_read) VALUES ($1, 'b/pub', true) RETURNING id`, s.orgB)
	q(&s.alice, `INSERT INTO principals (kind, name) VALUES ('user', 'alice') RETURNING id`)
	q(&s.bob, `INSERT INTO principals (kind, name) VALUES ('user', 'bob') RETURNING id`)
	q(&s.carol, `INSERT INTO principals (kind, name) VALUES ('user', 'carol') RETURNING id`)
	q(&s.team, `INSERT INTO teams (org_id, name) VALUES ($1, 'devs') RETURNING id`, s.orgA)
	var id int64
	q(&id, `INSERT INTO team_members (team_id, principal_id, source) VALUES ($1, $2, 'manual') RETURNING 1`, s.team, s.carol)
	// alice: write on org A, admin on repo A (max wins).
	q(&id, `INSERT INTO grants (principal_id, org_id, role) VALUES ($1, $2, 'write') RETURNING id`, s.alice, s.orgA)
	q(&id, `INSERT INTO grants (principal_id, repo_id, role) VALUES ($1, $2, 'admin') RETURNING id`, s.alice, s.repoA)
	// team devs: write on repo A.
	q(&id, `INSERT INTO grants (team_id, repo_id, role) VALUES ($1, $2, 'write') RETURNING id`, s.team, s.repoA)
	// bob: write on repo B.
	q(&id, `INSERT INTO grants (principal_id, repo_id, role) VALUES ($1, $2, 'write') RETURNING id`, s.bob, s.repoB)

	tok := func(dst *int64, principal int64, lookup, scope, expires string, revoked bool) {
		t.Helper()
		q(dst, `INSERT INTO credentials (principal_id, kind, lookup, scope, expires_at, revoked_at)
		        VALUES ($1, 'token', $2, $3::jsonb, now() + $4::interval, CASE WHEN $5 THEN now() END)
		        RETURNING id`, principal, []byte(lookup), scope, expires, revoked)
	}
	tok(&s.tokAlice, s.alice, "alice-full", `{}`, "1 day", false)
	tok(&s.tokNarrow, s.alice, "alice-narrow", fmt.Sprintf(`{"repos":[%d]}`, s.repoB), "1 day", false)
	tok(&s.tokCap, s.alice, "alice-cap", `{"max_role":"read"}`, "1 day", false)
	tok(&s.tokRevoked, s.alice, "alice-revoked", `{}`, "1 day", true)
	tok(&s.tokOld, s.alice, "alice-expired", `{}`, "-1 day", false)
	tok(&s.tokBob, s.bob, "bob", `{}`, "1 day", false)

	// One row in every org-fenced table: the fence's check runs per row, so it can only fail a
	// query that reaches a row (see TestRouterWithoutOrgContextErrors).
	for _, sql := range []string{
		`INSERT INTO refs (repo_id, org_id, name, target) VALUES ($1, $2, 'refs/heads/main', '\x0000000000000000000000000000000000000001')`,
		`INSERT INTO ref_log (repo_id, org_id, generation, txid, updates, principal_id, auth_method)
		 VALUES ($1, $2, 1, gen_random_uuid(), '[]', $3, 'token')`,
		`INSERT INTO txns (id, repo_id, org_id, router_id, state, base_generation) VALUES (gen_random_uuid(), $1, $2, 'r1', 'preparing', 0)`,
		`INSERT INTO backups (repo_id, org_id, generation, kind, object_key, sha256, bytes, wrapped_dek, kek_version)
		 VALUES ($1, $2, 1, 'full', 'k', decode(repeat('00', 32), 'hex'), 1, '\x00', 1)`,
		`INSERT INTO ref_rules (org_id, repo_id, pattern) VALUES ($2, $1, 'refs/heads/main')`,
		`INSERT INTO secret_findings (org_id, repo_id, rule_id, fingerprint, blob_oid, state, principal_id)
		 VALUES ($2, $1, 'r', '\x00', '\x00', 'open', $3)`,
		`INSERT INTO audit_log (org_id, actor_id, action, target) VALUES ($2, $3, 'test', '{}')`,
	} {
		// The ids are test integers, so plain substitution keeps each statement's parameters simple.
		sql = strings.NewReplacer("$1", fmt.Sprint(s.repoA), "$2", fmt.Sprint(s.orgA), "$3", fmt.Sprint(s.alice)).Replace(sql)
		if _, err := db.Super.Exec(ctx(t), sql); err != nil {
			t.Fatalf("seed %q: %v", sql, err)
		}
	}
	return s
}

// Design §11.3, run as the router under the target repo's org context, as the CAS does.
func TestEffectiveRole(t *testing.T) {
	db := srv.NewDB(t)
	s := seedData(t, db)
	router := db.Pool(t, "gitdb_router")

	var none int64
	cases := []struct {
		name       string
		principal  int64
		credential *int64
		repo, org  int64
		want       string // "" = no access
	}{
		{"max of org and repo grants", s.alice, nil, s.repoA, s.orgA, "admin"},
		{"full token", s.alice, &s.tokAlice, s.repoA, s.orgA, "admin"},
		{"team grant", s.carol, nil, s.repoA, s.orgA, "write"},
		{"no grant", s.bob, nil, s.repoA, s.orgA, ""},
		{"public_read, cross org", s.alice, nil, s.repoB, s.orgB, "read"},
		{"grant beats public_read", s.bob, nil, s.repoB, s.orgB, "write"},
		{"scope repo list excludes repo", s.alice, &s.tokNarrow, s.repoA, s.orgA, ""},
		{"scope repo list includes repo", s.alice, &s.tokNarrow, s.repoB, s.orgB, "read"},
		{"scope max_role caps", s.alice, &s.tokCap, s.repoA, s.orgA, "read"},
		{"revoked credential", s.alice, &s.tokRevoked, s.repoA, s.orgA, ""},
		{"expired credential", s.alice, &s.tokOld, s.repoA, s.orgA, ""},
		{"another principal's credential", s.alice, &s.tokBob, s.repoA, s.orgA, ""},
		{"unknown credential", s.alice, &none, s.repoA, s.orgA, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := effectiveRole(t, router, c.org, c.principal, c.credential, c.repo)
			if got != c.want {
				t.Errorf("effective role = %q, want %q", got, c.want)
			}
		})
	}

	t.Run("disabled principal", func(t *testing.T) {
		if _, err := db.Super.Exec(ctx(t), `UPDATE principals SET disabled_at = now() WHERE id = $1`, s.carol); err != nil {
			t.Fatal(err)
		}
		if got := effectiveRole(t, router, s.orgA, s.carol, nil, s.repoA); got != "" {
			t.Errorf("effective role = %q, want none", got)
		}
	})
	t.Run("deleted repo", func(t *testing.T) {
		if _, err := db.Super.Exec(ctx(t), `UPDATE repos SET deleted_at = now() WHERE id = $1`, s.repoA); err != nil {
			t.Fatal(err)
		}
		if got := effectiveRole(t, router, s.orgA, s.alice, nil, s.repoA); got != "" {
			t.Errorf("effective role = %q, want none", got)
		}
	})
	t.Run("wrong org context sees no repo", func(t *testing.T) {
		if got := effectiveRole(t, router, s.orgA, s.bob, nil, s.repoB); got != "" {
			t.Errorf("effective role = %q, want none", got)
		}
	})
}

func effectiveRole(t *testing.T, db store.TxBeginner, org, principal int64, credential *int64, repo int64) string {
	t.Helper()
	var role *string
	err := store.SecureTx(ctx(t), db, org, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx(t), `SELECT gitdb_effective_role($1, $2, $3)`, principal, credential, repo).Scan(&role)
	})
	if err != nil {
		t.Fatal(err)
	}
	if role == nil {
		return ""
	}
	return *role
}

// M0 exit criterion: gitdb_router without an org context gets an error, not empty results, on
// every tenant table.
//
// The fence's gitdb.current_org() runs when PostgreSQL evaluates the policy against a row, so
// the guarantee is "a query that reaches a fenced row errors". A query that matches no rows at
// all returns nothing, with or without a context. That's why the CAS (design §4.1) starts with
// SELECT … FROM repos WHERE id = $repo FOR UPDATE, which always reaches the repo's row.
func TestRouterWithoutOrgContextErrors(t *testing.T) {
	db := srv.NewDB(t)
	s := seedData(t, db)
	router := db.Conn(t, "gitdb_router")
	for _, tbl := range orgFenced {
		t.Run(tbl, func(t *testing.T) {
			sql := fmt.Sprintf("SELECT count(*) FROM %s", tbl)
			if tbl == "audit_log" { // insert-only for the router
				sql = fmt.Sprintf("INSERT INTO audit_log (org_id, action, target) VALUES (%d, 'test', '{}')", s.orgA)
			}
			_, err := router.Exec(ctx(t), sql)
			var pgErr *pgconn.PgError
			if !errors.As(err, &pgErr) || pgErr.Code != "42501" {
				t.Fatalf("%s without org context: err = %v, want insufficient_privilege", tbl, err)
			}
		})
	}
	t.Run("gitdb_effective_role", func(t *testing.T) {
		var role *string
		err := router.QueryRow(ctx(t), `SELECT gitdb_effective_role($1, NULL, $2)`, s.alice, s.repoA).Scan(&role)
		if err == nil {
			t.Fatalf("effective role without org context = %v, want an error", role)
		}
	})
}

// The org fence hides other orgs' rows and rejects writes of the wrong org_id; the context ends
// with the transaction, so a pooled connection doesn't carry it to the next request.
func TestOrgFence(t *testing.T) {
	db := srv.NewDB(t)
	s := seedData(t, db)
	router := db.Conn(t, "gitdb_router") // one connection, so the second transaction reuses it

	err := store.SecureTx(ctx(t), router, s.orgA, func(tx pgx.Tx) error {
		var n int
		if err := tx.QueryRow(ctx(t), `SELECT count(*) FROM repos`).Scan(&n); err != nil {
			return err
		}
		if n != 1 {
			t.Errorf("org A sees %d repos, want 1", n)
		}
		if err := tx.QueryRow(ctx(t), `SELECT count(*) FROM repos WHERE id = $1`, s.repoB).Scan(&n); err != nil {
			return err
		}
		if n != 0 {
			t.Errorf("org A sees org B's repo")
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	err = store.SecureTx(ctx(t), router, s.orgA, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx(t), `INSERT INTO refs (repo_id, org_id, name, target) VALUES ($1, $2, 'refs/heads/x', $3)`,
			s.repoB, s.orgB, make([]byte, 20))
		return err
	})
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "42501" {
		t.Fatalf("writing org B's ref under org A: err = %v, want an RLS violation", err)
	}

	// The context ended with the transaction.
	if _, err := router.Exec(ctx(t), `SELECT count(*) FROM repos`); err == nil {
		t.Fatal("org context leaked past SecureTx")
	}
}

// Design §11.7: a node may only advance its own replicas' applied_generation, and may not touch
// other columns.
func TestNodeReplicasPolicy(t *testing.T) {
	db := srv.NewDB(t)
	s := seedData(t, db)
	for _, n := range []string{"n1", "n2"} {
		if _, err := db.Super.Exec(ctx(t), `INSERT INTO nodes (id, control_addr, bulk_addr, state, last_heartbeat, capacity_bytes)
			VALUES ($1, 'c', 'b', 'active', now(), 1)`, n); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Super.Exec(ctx(t), `INSERT INTO replicas (repo_id, node_id, state) VALUES ($1, $2, 'healthy')`, s.repoA, n); err != nil {
			t.Fatal(err)
		}
	}
	n1 := db.Conn(t, db.CreateNodeLogin(t, "n1"))

	tag, err := n1.Exec(ctx(t), `UPDATE replicas SET applied_generation = 5, updated_at = now() WHERE node_id = 'n1'`)
	if err != nil || tag.RowsAffected() != 1 {
		t.Fatalf("own replica: %v rows, err %v", tag.RowsAffected(), err)
	}
	tag, err = n1.Exec(ctx(t), `UPDATE replicas SET applied_generation = 5 WHERE node_id = 'n2'`)
	if err != nil || tag.RowsAffected() != 0 {
		t.Fatalf("other node's replica: %v rows, err %v; want 0 rows", tag.RowsAffected(), err)
	}
	if _, err = n1.Exec(ctx(t), `UPDATE replicas SET state = 'removing' WHERE node_id = 'n1'`); err == nil {
		t.Fatal("node updated replicas.state; want permission denied")
	}
	tag, err = n1.Exec(ctx(t), `UPDATE nodes SET last_heartbeat = now() WHERE id IN ('n1', 'n2')`)
	if err != nil || tag.RowsAffected() != 1 {
		t.Fatalf("heartbeat: %v rows, err %v; want only its own row", tag.RowsAffected(), err)
	}
	if _, err = n1.Exec(ctx(t), `UPDATE nodes SET state = 'active' WHERE id = 'n1'`); err == nil {
		t.Fatal("node updated its own state; want permission denied (only the reconciler marks nodes)")
	}
}
