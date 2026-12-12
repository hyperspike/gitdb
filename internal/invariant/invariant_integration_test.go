//go:build integration

package invariant_test

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/hyperspike/gitdb/internal/invariant"
	"github.com/hyperspike/gitdb/internal/store/pgtest"
)

var srv *pgtest.Server

func TestMain(m *testing.M) { os.Exit(pgtest.RunMain(m, &srv)) }

func exec(t *testing.T, d *pgtest.DB, sql string) {
	t.Helper()
	if _, err := d.Super.Exec(context.Background(), sql); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
}

func TestChecks(t *testing.T) {
	d := srv.NewDB(t)
	ctx := context.Background()
	exec(t, d, `INSERT INTO orgs (id, name) VALUES (1, 'a')`)
	exec(t, d, `INSERT INTO repos (id, org_id, path, generation) VALUES (1, 1, 'a/x', 5), (2, 1, 'a/y', 1)`)
	exec(t, d, `INSERT INTO nodes (id, control_addr, bulk_addr, state, last_heartbeat, capacity_bytes)
	            VALUES ('n1','c','b','active',now(),1), ('n2','c','b','active',now(),1)`)
	exec(t, d, `INSERT INTO replicas (repo_id, node_id, state, applied_generation) VALUES (1,'n1','healthy',5), (1,'n2','healthy',4), (2,'n1','healthy',1)`)

	env := invariant.Env{DB: d.Pool(t, "gitdb_reconciler"), TxnTTL: time.Hour}
	r, err := invariant.Run(ctx, env)
	if err != nil || !r.OK() {
		t.Fatalf("clean cluster: %v, %v", r, err)
	}

	// A replica ahead of PostgreSQL, and a transaction open for two hours.
	exec(t, d, `UPDATE replicas SET applied_generation = 6 WHERE repo_id = 1 AND node_id = 'n2'`)
	exec(t, d, `INSERT INTO txns (id, repo_id, org_id, router_id, state, base_generation, started_at)
	            VALUES (gen_random_uuid(), 2, 1, 'r1', 'preparing', 1, now() - interval '2 hours'),
	                   (gen_random_uuid(), 2, 1, 'r1', 'preparing', 1, now())`)
	env.History = func(context.Context) ([]invariant.Transition, error) {
		return []invariant.Transition{
			{Repo: 1, Node: "n1", From: 4, To: 5},
			{Repo: 2, Node: "n1", From: 3, To: 1, At: time.Now()},
		}, nil
	}
	r, err = invariant.Run(ctx, env)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]invariant.Violation{}
	for _, v := range r.Violations {
		got[v.Check] = v
	}
	if v := got["generations"]; v.Repo != 1 || v.Node != "n2" || !strings.Contains(v.Evidence, "applied_generation 6, repos.generation 5") {
		t.Errorf("generations: %+v", v)
	}
	if v := got["stuck-txns"]; v.Repo != 2 || !strings.Contains(v.Evidence, "preparing for 2h") {
		t.Errorf("stuck-txns: %+v", v)
	}
	if v := got["I4-monotonic-apply"]; v.Repo != 2 || !strings.Contains(v.Evidence, "3 -> 1") {
		t.Errorf("I4: %+v", v)
	}
	if len(r.Violations) != 3 {
		t.Errorf("want 3 violations, got:\n%s", r)
	}

	env.Repo = 1 // scoped to one repo
	r, err = invariant.Run(ctx, env)
	if err != nil || len(r.Violations) != 1 || r.Violations[0].Check != "generations" {
		t.Errorf("scoped to repo 1: %s, %v", r, err)
	}
}
