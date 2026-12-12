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

// fakeNodes serves I1/I2 from maps: refs per node, and the nodes missing objects.
type fakeNodes struct {
	refs    map[string]map[string]string
	missing map[string]bool
	down    map[string]bool
	// lacks names tips a node doesn't hold the closure of, when not missing altogether.
	lacks map[string]map[string]bool
}

func (f fakeNodes) Refs(_ context.Context, node string, _ int64) (map[string]string, error) {
	if f.down[node] {
		return nil, invariant.ErrUnavailable
	}
	return f.refs[node], nil
}

func (f fakeNodes) Closure(_ context.Context, node string, _ int64, tips []string) error {
	switch {
	case f.down[node]:
		return invariant.ErrUnavailable
	case f.missing[node]:
		return invariant.ErrMissing
	}
	for _, tip := range tips {
		if f.lacks[node][tip] {
			return invariant.ErrMissing
		}
	}
	return nil
}

// I1 counts per tip: two pushes to different refs promoted on {n1, n3} and {n2, n3} put every
// object on two replicas though only n3 holds them all.
func TestObjectsOnQuorumPerTip(t *testing.T) {
	d := srv.NewDB(t)
	ctx := context.Background()
	exec(t, d, `INSERT INTO orgs (id, name) VALUES (1, 'a')`)
	exec(t, d, `INSERT INTO repos (id, org_id, path, generation) VALUES (1, 1, 'a/x', 2)`)
	exec(t, d, `INSERT INTO nodes (id, control_addr, bulk_addr, state, last_heartbeat, capacity_bytes)
	            VALUES ('n1','c','b','active',now(),1), ('n2','c','b','active',now(),1), ('n3','c','b','active',now(),1)`)
	exec(t, d, `INSERT INTO replicas (repo_id, node_id, state, applied_generation) VALUES (1,'n1','healthy',2), (1,'n2','healthy',2), (1,'n3','healthy',2)`)
	exec(t, d, `INSERT INTO refs (repo_id, org_id, name, target) VALUES
		(1, 1, 'refs/heads/main', decode('`+oid("a")+`', 'hex')), (1, 1, 'refs/heads/dev', decode('`+oid("b")+`', 'hex'))`)
	nodes := fakeNodes{missing: map[string]bool{}, down: map[string]bool{}, lacks: map[string]map[string]bool{
		"n1": {oid("b"): true}, "n2": {oid("a"): true}}}
	env := invariant.Env{DB: d.Pool(t, "gitdb_reconciler"), TxnTTL: time.Hour, Nodes: nodes}
	r, err := invariant.Run(ctx, env, invariant.ObjectsOnQuorum)
	if err != nil || !r.OK() {
		t.Fatalf("split quorums: %s, %v", r, err)
	}
	nodes.lacks["n3"] = map[string]bool{oid("b"): true}
	r, err = invariant.Run(ctx, env, invariant.ObjectsOnQuorum)
	if err != nil || len(r.Violations) != 1 || !strings.Contains(r.Violations[0].Evidence, "refs/heads/dev") {
		t.Fatalf("dev on one replica: %s, %v", r, err)
	}
}

func oid(c string) string { return strings.Repeat(c, 40) }

// I2 rewinds PostgreSQL's refs through ref_log to each replica's applied_generation; I1 counts
// replicas holding every reachable object.
func TestReplicaChecks(t *testing.T) {
	d := srv.NewDB(t)
	ctx := context.Background()
	exec(t, d, `INSERT INTO orgs (id, name) VALUES (1, 'a')`)
	exec(t, d, `INSERT INTO principals (id, kind, name) VALUES (1, 'user', 'u')`)
	exec(t, d, `INSERT INTO repos (id, org_id, path, generation) VALUES (1, 1, 'a/x', 3)`)
	exec(t, d, `INSERT INTO nodes (id, control_addr, bulk_addr, state, last_heartbeat, capacity_bytes)
	            VALUES ('n1','c','b','active',now(),1), ('n2','c','b','active',now(),1), ('n3','c','b','active',now(),1)`)
	exec(t, d, `INSERT INTO replicas (repo_id, node_id, state, applied_generation) VALUES (1,'n1','healthy',3), (1,'n2','healthy',2), (1,'n3','healthy',0)`)
	// gen 1: create main=a; gen 2: create dev=b; gen 3: main a->c, delete dev.
	exec(t, d, `INSERT INTO ref_log (repo_id, org_id, generation, txid, updates, principal_id, auth_method) VALUES
		(1, 1, 1, gen_random_uuid(), '[{"name":"refs/heads/main","new":"`+oid("a")+`"}]', 1, 'token'),
		(1, 1, 2, gen_random_uuid(), '[{"name":"refs/heads/dev","new":"`+oid("b")+`"}]', 1, 'token'),
		(1, 1, 3, gen_random_uuid(), '[{"name":"refs/heads/main","old":"`+oid("a")+`","new":"`+oid("c")+`"},{"name":"refs/heads/dev","old":"`+oid("b")+`"}]', 1, 'token')`)
	exec(t, d, `INSERT INTO refs (repo_id, org_id, name, target) VALUES (1, 1, 'refs/heads/main', decode('`+oid("c")+`', 'hex'))`)

	nodes := fakeNodes{refs: map[string]map[string]string{
		"n1": {"refs/heads/main": oid("c")},
		"n2": {"refs/heads/main": oid("a"), "refs/heads/dev": oid("b")},
		"n3": {},
	}, missing: map[string]bool{"n3": true}, down: map[string]bool{}}
	env := invariant.Env{DB: d.Pool(t, "gitdb_reconciler"), TxnTTL: time.Hour, Nodes: nodes}
	r, err := invariant.Run(ctx, env, invariant.LocalRefs, invariant.ObjectsOnQuorum)
	if err != nil || !r.OK() {
		t.Fatalf("consistent replicas: %s, %v", r, err)
	}

	// n2's dev points elsewhere; only n1 holds the objects.
	nodes.refs["n2"]["refs/heads/dev"] = oid("d")
	nodes.missing["n2"] = true
	r, err = invariant.Run(ctx, env, invariant.LocalRefs, invariant.ObjectsOnQuorum)
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Violations) != 2 || r.Violations[0].Check != "I2-local-refs" || r.Violations[0].Node != "n2" ||
		!strings.Contains(r.Violations[0].Evidence, "refs/heads/dev") || r.Violations[1].Check != "I1-objects-on-quorum" {
		t.Fatalf("violations:\n%s", r)
	}

	// With n2 unreachable, neither check can condemn it.
	nodes.down["n2"] = true
	r, err = invariant.Run(ctx, env, invariant.LocalRefs, invariant.ObjectsOnQuorum)
	if err != nil || !r.OK() {
		t.Fatalf("n2 down: %s, %v", r, err)
	}
}
