//go:build integration

package store_test

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/hyperspike/gitdb/internal/auth"
	"github.com/hyperspike/gitdb/internal/router"
	"github.com/hyperspike/gitdb/internal/store"
	"github.com/hyperspike/gitdb/internal/transport"
)

func isPerm(err error) bool {
	var pe *pgconn.PgError
	return errors.As(err, &pe) && pe.Code == "42501"
}

// fencedWrites are, per org-fenced table, an UPDATE (run with WHERE org_id = org A) and an INSERT of a row
// for org A (%[1]d = repo A, %[2]d = org A, %[3]d = alice).
var fencedWrites = map[string][2]string{
	"repos":           {`UPDATE repos SET read_only = read_only`, `INSERT INTO repos (org_id, path) VALUES (%[2]d, 'a/new')`},
	"refs":            {`UPDATE refs SET target = target`, `INSERT INTO refs (repo_id, org_id, name, target) VALUES (%[1]d, %[2]d, 'refs/heads/x', '\x00')`},
	"ref_log":         {`UPDATE ref_log SET updates = updates`, `INSERT INTO ref_log (repo_id, org_id, generation, txid, updates, principal_id, auth_method) VALUES (%[1]d, %[2]d, 9, gen_random_uuid(), '[]', %[3]d, 'token')`},
	"txns":            {`UPDATE txns SET router_id = router_id`, `INSERT INTO txns (id, repo_id, org_id, router_id, state, base_generation) VALUES (gen_random_uuid(), %[1]d, %[2]d, 'r', 'preparing', 0)`},
	"ref_rules":       {`UPDATE ref_rules SET pattern = pattern`, `INSERT INTO ref_rules (org_id, repo_id, pattern) VALUES (%[2]d, %[1]d, 'refs/tags/*')`},
	"secret_findings": {`UPDATE secret_findings SET state = state`, `INSERT INTO secret_findings (org_id, repo_id, rule_id, fingerprint, blob_oid, state, principal_id) VALUES (%[2]d, %[1]d, 'r', '\x01', '\x01', 'open', %[3]d)`},
	"audit_log":       {``, `INSERT INTO audit_log (org_id, action, target) VALUES (%[2]d, 't', '{}')`},
	"backups":         {``, ``},
}

// M1.T6: under org B's context the router sees none of org A's rows, changes none of them, and
// can't create any; the §4.1 CAS's FOR UPDATE and the ON CONFLICT upsert stay inside the fence.
func TestTenantIsolationRouter(t *testing.T) {
	db := srv.NewDB(t)
	s := seedData(t, db)
	pool := db.Pool(t, "gitdb_router")
	sub := func(sql string) string { return fmt.Sprintf(sql, s.repoA, s.orgA, s.alice) }
	for _, tbl := range orgFenced {
		t.Run(tbl, func(t *testing.T) {
			// Read: 0 rows, no error (audit_log is insert-only for the router).
			if tbl != "audit_log" {
				err := store.SecureTx(ctx(t), pool, s.orgB, func(tx pgx.Tx) error {
					var n int
					if err := tx.QueryRow(ctx(t), "SELECT count(*) FROM "+tbl+" WHERE org_id = $1", s.orgA).Scan(&n); err != nil {
						return err
					}
					if n != 0 {
						t.Errorf("org B reads %d of org A's %s", n, tbl)
					}
					return nil
				})
				if err != nil {
					t.Fatal(err)
				}
			}
			w := fencedWrites[tbl]
			if w[0] != "" {
				err := store.SecureTx(ctx(t), pool, s.orgB, func(tx pgx.Tx) error {
					tag, err := tx.Exec(ctx(t), w[0]+" WHERE org_id = $1", s.orgA)
					if err == nil && tag.RowsAffected() != 0 {
						t.Errorf("org B updated %d of org A's %s", tag.RowsAffected(), tbl)
					}
					return err
				})
				if err != nil && !isPerm(err) {
					t.Fatal(err)
				}
			}
			if w[1] != "" {
				err := store.SecureTx(ctx(t), pool, s.orgB, func(tx pgx.Tx) error {
					_, err := tx.Exec(ctx(t), sub(w[1]))
					return err
				})
				if !isPerm(err) {
					t.Errorf("org B inserting into org A's %s: err = %v, want 42501", tbl, err)
				}
			}
		})
	}

	t.Run("FOR UPDATE", func(t *testing.T) {
		err := store.SecureTx(ctx(t), pool, s.orgB, func(tx pgx.Tx) error {
			rows, err := tx.Query(ctx(t), `SELECT generation FROM repos WHERE id = $1 FOR UPDATE`, s.repoA)
			if err != nil {
				return err
			}
			defer rows.Close()
			if rows.Next() {
				t.Error("org B locked org A's repo row")
			}
			return rows.Err()
		})
		if err != nil {
			t.Fatal(err)
		}
	})
	t.Run("ON CONFLICT DO UPDATE", func(t *testing.T) {
		// Org A's refs/heads/main exists. An upsert claiming org B's id for it can't insert
		// (WITH CHECK) and can't update the hidden conflicting row.
		for _, org := range []int64{s.orgA, s.orgB} {
			err := store.SecureTx(ctx(t), pool, s.orgB, func(tx pgx.Tx) error {
				_, err := tx.Exec(ctx(t), `INSERT INTO refs (repo_id, org_id, name, target) VALUES ($1, $2, 'refs/heads/main', '\x02')
					ON CONFLICT (repo_id, name) DO UPDATE SET target = EXCLUDED.target`, s.repoA, org)
				return err
			})
			if err == nil {
				t.Errorf("upsert of org A's ref under org B with org_id %d succeeded", org)
			}
		}
		var target []byte
		if err := db.Super.QueryRow(ctx(t), `SELECT target FROM refs WHERE repo_id = $1 AND name = 'refs/heads/main'`, s.repoA).Scan(&target); err != nil {
			t.Fatal(err)
		}
		if target[len(target)-1] != 1 {
			t.Fatalf("org A's ref changed: %x", target)
		}
	})
	t.Run("admin functions", func(t *testing.T) {
		// Creating a repo in org A while the context says org B fails closed.
		err := store.SecureTx(ctx(t), pool, s.orgB, func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx(t), `SELECT gitdb.admin_create_repo($1, NULL, $2, 'a/sneaky', false)`, s.alice, s.orgA)
			return err
		})
		if !isPerm(err) {
			t.Fatalf("admin_create_repo across orgs: %v", err)
		}
	})
	t.Run("F33 CAS without the repo's org", func(t *testing.T) {
		rs := store.RouterStore{Pool: pool}
		repo := router.Repo{ID: transport.RepoID(s.repoA), Org: s.orgB}
		_, err := rs.Commit(ctx(t), router.CommitRequest{Repo: repo, Tx: transport.TxID{6: 0x40, 8: 0x80, 15: 1},
			Principal: &auth.Principal{ID: s.alice, Method: "token"},
			Commands:  []router.CommitCommand{{Name: "refs/heads/main", Old: append(make([]byte, 19), 1), New: append(make([]byte, 19), 3)}}})
		if !errors.Is(err, router.ErrNoOrgContext) {
			t.Fatalf("CAS under the wrong org: %v, want ErrNoOrgContext", err)
		}
	})
}

// M1.T6, the other roles: nodes can't read or write tenant data beyond what Apply needs,
// the reconciler can't touch grants (it writes refs only to restore, M4.B2), and backup can't
// write anything.
func TestTenantIsolationOtherRoles(t *testing.T) {
	db := srv.NewDB(t)
	s := seedData(t, db)
	node := db.Conn(t, db.CreateNodeLogin(t, "n1"))
	rec := db.Conn(t, "gitdb_reconciler")
	backup := db.Conn(t, "gitdb_backup")
	sub := func(sql string) string { return fmt.Sprintf(sql, s.repoA, s.orgA, s.alice) }

	for _, c := range []struct {
		role string
		conn *pgx.Conn
		sql  string
	}{
		{"node", node, `SELECT router_id FROM txns`},
		{"node", node, `SELECT org_id FROM txns`},
		{"node", node, `SELECT count(*) FROM credentials`},
		{"node", node, `SELECT count(*) FROM grants`},
		{"node", node, sub(fencedWrites["refs"][1])},
		{"node", node, `UPDATE repos SET generation = generation + 1`},
		{"node", node, sub(fencedWrites["ref_log"][1])},
		{"reconciler", rec, `INSERT INTO grants (principal_id, org_id, role) VALUES (1, 1, 'admin')`},
		{"reconciler", rec, `UPDATE grants SET role = 'admin'`},
		{"backup", backup, sub(fencedWrites["refs"][1])},
		{"backup", backup, `UPDATE repos SET read_only = true`},
		{"backup", backup, `DELETE FROM ref_log`},
		{"router", nil, `SELECT count(*) FROM credentials`},
		{"router", nil, `INSERT INTO grants (principal_id, org_id, role) VALUES (1, 1, 'admin')`},
		{"router", nil, `UPDATE principals SET is_site_admin = true`},
	} {
		conn := c.conn
		if conn == nil {
			conn = db.Conn(t, "gitdb_router")
		}
		if _, err := conn.Exec(ctx(t), c.sql); !isPerm(err) {
			t.Errorf("%s: %q: err = %v, want permission denied", c.role, c.sql, err)
		}
	}
	// The node and the reconciler are cluster roles: they read repos across orgs by design
	// (Apply and heal need it).
	count := func(conn interface {
		QueryRow(context.Context, string, ...any) pgx.Row
	}, sql string) int {
		t.Helper()
		var n int
		if err := conn.QueryRow(ctx(t), sql).Scan(&n); err != nil {
			t.Fatalf("%q: %v", sql, err)
		}
		return n
	}
	if n := count(node, `SELECT count(*) FROM repos`); n != 2 {
		t.Fatalf("node reads %d repos, want 2", n)
	}
	// Refs only of repos the node holds a replica of (healing, M2.C2): none yet.
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := db.Super.Exec(ctx(t), sql, args...); err != nil {
			t.Fatalf("%q: %v", sql, err)
		}
	}
	exec(`INSERT INTO refs (repo_id, org_id, name, target) VALUES ($1, $2, 'refs/heads/b', '\x0000000000000000000000000000000000000002')`, s.repoB, s.orgB)
	if n := count(node, `SELECT count(*) FROM refs`); n != 0 {
		t.Fatalf("node with no replicas reads %d refs", n)
	}
	exec(`INSERT INTO nodes (id, control_addr, bulk_addr, state, last_heartbeat, capacity_bytes)
		VALUES ('n1', 'c', 'b', 'active', now(), 1)`)
	exec(`INSERT INTO replicas (repo_id, node_id, state) VALUES ($1, 'n1', 'healthy')`, s.repoA)
	if got, want := count(node, `SELECT count(*) FROM refs`), count(db.Super, fmt.Sprintf(`SELECT count(*) FROM refs WHERE repo_id = %d`, s.repoA)); got != want || want == 0 {
		t.Fatalf("node replicating repo A reads %d refs, want repo A's %d", got, want)
	}
	exec(`UPDATE replicas SET state = 'removing' WHERE node_id = 'n1'`)
	if n := count(node, `SELECT count(*) FROM refs`); n != 0 {
		t.Fatalf("node with a removing replica reads %d refs", n)
	}
	// Txn ids only of live txns (the incoming sweep, M2.C4).
	exec(`INSERT INTO txns (id, repo_id, org_id, router_id, state, base_generation, finished_at)
		VALUES (gen_random_uuid(), $1, $2, 'r', 'preparing', 0, NULL), (gen_random_uuid(), $1, $2, 'r', 'aborted', 0, now())`, s.repoA, s.orgA)
	if got, want := count(node, `SELECT count(*) FROM txns`), count(db.Super, `SELECT count(*) FROM txns WHERE state IN ('preparing', 'promoted')`); got != want {
		t.Fatalf("node reads %d txns, want the %d live ones", got, want)
	}
}
