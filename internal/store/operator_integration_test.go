//go:build integration

package store_test

import (
	"strings"
	"testing"
	"time"

	"github.com/hyperspike/gitdb/internal/store"
)

// M4.K1: what gitdb_operator may do (migration 0022). It reads node and replica counts,
// changes node states with an audit row, creates and disables node logins, and sees nothing
// of a repo but its generation.
func TestOperatorStore(t *testing.T) {
	db := srv.NewDB(t)
	s := seedData(t, db)
	for _, q := range []string{
		`INSERT INTO nodes (id, control_addr, bulk_addr, state, last_heartbeat, capacity_bytes)
		 VALUES ('k1', 'a:1', 'a:2', 'active', now(), 1), ('k2', 'b:1', 'b:2', 'active', now(), 1),
		        ('k3', 'c:1', 'c:2', 'active', now() - interval '1 hour', 1)`,
		`UPDATE repos SET generation = 3`,
		`INSERT INTO replicas (repo_id, node_id, state, applied_generation) VALUES
		   ($1, 'k1', 'healthy', 3), ($1, 'k2', 'healing', 0), ($1, 'k3', 'healthy', 3),
		   ($2, 'k1', 'healthy', 3), ($2, 'k2', 'healthy', 2),
		   ($2, 'k3', 'removing', 3)`, // drained: not counted
	} {
		var args []any
		if strings.Contains(q, "$1") {
			args = []any{s.repoA, s.repoB}
		}
		if _, err := db.Super.Exec(ctx(t), q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	op := store.OperatorStore{Pool: db.Pool(t, "gitdb_operator")}

	nodes, err := op.Nodes(ctx(t))
	if err != nil {
		t.Fatal(err)
	}
	got := map[string][2]int{}
	for _, n := range nodes {
		got[n.ID] = [2]int{n.Replicas, n.Behind}
	}
	want := map[string][2]int{"k1": {2, 0}, "k2": {2, 2}, "k3": {1, 0}}
	for id, w := range want {
		if got[id] != w {
			t.Errorf("node %s: replicas, behind = %v, want %v", id, got[id], w)
		}
	}
	// repoA: healthy on k1 and k3, but k3's heartbeat is stale; repoB: healthy on k1 and k2.
	if n, err := op.BelowQuorum(ctx(t), 2, time.Minute); err != nil || n != 1 {
		t.Errorf("BelowQuorum = %d, %v; want 1", n, err)
	}

	// Failure domains (migration 0023).
	if err := op.SetNodeDomain(ctx(t), "k1", "zone-a", "host-1"); err != nil {
		t.Fatal(err)
	}
	if nodes, err := op.Nodes(ctx(t)); err != nil || nodes[0].Zone != "zone-a" || nodes[0].Host != "host-1" {
		t.Fatalf("domain not written: %+v, %v", nodes, err)
	}

	if prev, err := op.SetNodeState(ctx(t), "k2", "drain"); err != nil || prev != "active" {
		t.Fatalf("drain: %q, %v", prev, err)
	}
	if _, err := op.SetNodeState(ctx(t), "k3", "dead"); err != nil {
		t.Fatal(err)
	}
	var audits int
	if err := db.Super.QueryRow(ctx(t), `SELECT count(*) FROM audit_log WHERE action IN ('node.drain', 'node.dead') AND org_id IS NULL`).Scan(&audits); err != nil || audits != 2 {
		t.Fatalf("%d audit rows (%v), want 2", audits, err)
	}

	// Logins: created in gitdb_node, idempotent, disabled on retirement.
	for range 2 {
		if _, err := op.EnsureNodeLogin(ctx(t), "k4"); err != nil {
			t.Fatal(err)
		}
	}
	var login, member bool
	if err := db.Super.QueryRow(ctx(t), `SELECT rolcanlogin, pg_has_role(oid, 'gitdb_node', 'USAGE') FROM pg_roles WHERE rolname = 'node_k4'`).Scan(&login, &member); err != nil || !login || !member {
		t.Fatalf("node_k4: login %v, member %v (%v)", login, member, err)
	}
	if err := op.DisableNodeLogin(ctx(t), "k4"); err != nil {
		t.Fatal(err)
	}
	if err := db.Super.QueryRow(ctx(t), `SELECT rolcanlogin FROM pg_roles WHERE rolname = 'node_k4'`).Scan(&login); err != nil || login {
		t.Fatalf("node_k4 still logs in (%v)", err)
	}
	if err := op.DisableNodeLogin(ctx(t), "nonexistent"); err != nil {
		t.Fatal(err)
	}

	// gitdb-admin node login makes one too, with a pool of its own, and lets a disabled one
	// log in again; the id's hyphens are quoted.
	for i, want := range []bool{true, false} {
		created, err := store.EnsureNodeLoginDSN(ctx(t), db.DSN("gitdb_operator"), "hg-pod-0")
		if err != nil || created != want {
			t.Fatalf("try %d: created %v (%v), want %v", i, created, err, want)
		}
	}
	if err := op.DisableNodeLogin(ctx(t), "hg-pod-0"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.EnsureNodeLoginDSN(ctx(t), db.DSN("gitdb_operator"), "hg-pod-0"); err != nil {
		t.Fatal(err)
	}
	if err := db.Super.QueryRow(ctx(t), `SELECT rolcanlogin AND pg_has_role(oid, 'gitdb_node', 'USAGE') FROM pg_roles WHERE rolname = 'node_hg-pod-0'`).Scan(&login); err != nil || !login {
		t.Fatalf("node_hg-pod-0 doesn't log in as a node (%v)", err)
	}

	// What it may not do.
	conn := db.Conn(t, "gitdb_operator")
	for _, q := range []string{
		`SELECT path FROM repos`,
		`SELECT name FROM refs`,
		`SELECT name FROM orgs`,
		`UPDATE nodes SET control_addr = 'evil:1'`,
		`DELETE FROM replicas`,
		`INSERT INTO audit_log (org_id, action, target) VALUES (1, 'x', '{}')`,
		`ALTER ROLE gitdb_router PASSWORD 'x'`,
		`ALTER ROLE gitdb_operator BYPASSRLS`,
		`SET ROLE gitdb_node`,
		`CREATE ROLE sneaky LOGIN IN ROLE gitdb_reconciler`,
	} {
		if _, err := conn.Exec(ctx(t), q); err == nil {
			t.Errorf("gitdb_operator could run %s", q)
		}
	}
	// ADMIN OPTION without inheritance: it isn't a node.
	var inherits bool
	if err := conn.QueryRow(ctx(t), `SELECT pg_has_role('gitdb_operator', 'gitdb_node', 'USAGE')`).Scan(&inherits); err != nil || inherits {
		t.Errorf("gitdb_operator has gitdb_node's privileges (%v)", err)
	}
}
