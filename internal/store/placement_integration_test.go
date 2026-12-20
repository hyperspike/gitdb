//go:build integration

package store_test

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/hyperspike/gitdb/internal/reconciler"
	"github.com/hyperspike/gitdb/internal/store"
	"github.com/hyperspike/gitdb/internal/transport"
)

// Placement by failure domain (design §7, migration 0023): replacements avoid the hosts the
// surviving replicas are on, a repo with two replicas on one host is moved once a node on
// another host exists, FinishSeed gives up the worst-placed replica, and the status counts
// what is left.
func TestPlacementByFailureDomain(t *testing.T) {
	db := srv.NewDB(t)
	s := seedData(t, db)
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := db.Super.Exec(ctx(t), sql, args...); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	addNode := func(id, zone, host string, free int64) {
		t.Helper()
		exec(`INSERT INTO nodes (id, control_addr, bulk_addr, state, last_heartbeat, capacity_bytes, zone, host)
			VALUES ($1, $1 || ':1', $1 || ':2', 'active', now(), $2, $3, $4)`, id, free, zone, host)
	}
	// The K1 rehearsal's shape: n1 and n2 share h1.
	addNode("n1", "", "h1", 100)
	addNode("n2", "", "h1", 90)
	addNode("n3", "", "h2", 50)
	exec(`UPDATE repos SET generation = 3`)
	exec(`INSERT INTO replicas (repo_id, node_id, state, applied_generation) VALUES
		($1, 'n1', 'healthy', 3), ($1, 'n2', 'healthy', 3), ($1, 'n3', 'healthy', 3)`, s.repoA)

	rs := store.ReconcilerStore{Pool: db.Pool(t, "gitdb_reconciler")}
	const alive = time.Minute
	status := func() (int, int) {
		t.Helper()
		st, err := rs.ClusterStatus(ctx(t), 2, alive, time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		return st.SharedHost, st.ZoneShort
	}
	moves := func() []reconciler.Placement {
		t.Helper()
		got, err := rs.AddSpreadMoves(ctx(t), 2, alive, 10)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	states := func(repo int64) map[string]string {
		t.Helper()
		rows, err := db.Super.Query(ctx(t), `SELECT node_id, state FROM replicas WHERE repo_id = $1`, repo)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		out := map[string]string{}
		for rows.Next() {
			var n, st string
			if err := rows.Scan(&n, &st); err != nil {
				t.Fatal(err)
			}
			out[n] = st
		}
		return out
	}

	// Two hosts: nowhere better to go. Counted, not moved.
	if h, _ := status(); h != 1 {
		t.Fatalf("SharedHost = %d, want 1", h)
	}
	if got := moves(); len(got) != 0 {
		t.Fatalf("moved with no third host: %v", got)
	}

	// A third host appears: one move, onto it, and no second while it seeds.
	addNode("n4", "", "h3", 10)
	if got := moves(); len(got) != 1 || got[0] != (reconciler.Placement{Repo: transport.RepoID(s.repoA), Node: "n4"}) {
		t.Fatalf("moves = %v, want repo A onto n4", got)
	}
	if got := moves(); len(got) != 0 {
		t.Fatalf("second move while seeding: %v", got)
	}

	// Seeded: n4 turns healthy, and n2 (on the shared host, less free space than n1) goes.
	exec(`UPDATE replicas SET applied_generation = 3 WHERE node_id = 'n4'`)
	if ok, err := rs.FinishSeed(ctx(t), transport.RepoID(s.repoA), "n4", 3); err != nil || !ok {
		t.Fatalf("FinishSeed: %v, %v", ok, err)
	}
	want := map[string]string{"n1": "healthy", "n2": "removing", "n3": "healthy", "n4": "healthy"}
	if got := states(s.repoA); !mapsEqual(got, want) {
		t.Fatalf("replicas = %v, want %v", got, want)
	}
	if h, z := status(); h != 0 || z != 0 {
		t.Fatalf("after the move: SharedHost %d, ZoneShort %d; want 0, 0", h, z)
	}

	// A replacement avoids the survivors' hosts, over more free space. Repo B is on n1 (h1),
	// n3 (h2) and n4 (h3); n3 dies. n2 has the space but shares h1 with n1; n5 is on h4.
	addNode("n5", "", "h4", 1)
	exec(`INSERT INTO replicas (repo_id, node_id, state, applied_generation) VALUES
		($1, 'n1', 'healthy', 3), ($1, 'n3', 'healthy', 3), ($1, 'n4', 'healthy', 3)`, s.repoB)
	exec(`UPDATE nodes SET state = 'dead' WHERE id = 'n3'`)
	placed, err := rs.AddReplacements(ctx(t), 3, 2, 2, alive, 10)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(placed, reconciler.Placement{Repo: transport.RepoID(s.repoB), Node: "n5"}) {
		t.Fatalf("replacements = %v, want repo B onto n5 (another host) rather than n2", placed)
	}

	// n3 held repo A too, so A got a replacement as well. Finish both: n3's replicas go.
	exec(`UPDATE replicas SET applied_generation = 3 WHERE node_id = 'n5'`)
	for _, repo := range []int64{s.repoA, s.repoB} {
		if ok, err := rs.FinishSeed(ctx(t), transport.RepoID(repo), "n5", 3); err != nil || !ok {
			t.Fatalf("FinishSeed repo %d on n5: %v, %v", repo, ok, err)
		}
		if st := states(repo)["n3"]; st != "removing" {
			t.Fatalf("repo %d on dead n3 is %s, want removing", repo, st)
		}
	}

	// Zones: every replica is in zone a, and n6 in zone b holds none. Both repos are short of
	// a zone, and each moves one replica there.
	exec(`UPDATE nodes SET zone = 'a' WHERE id <> 'n3'`)
	addNode("n6", "b", "h6", 1)
	if h, z := status(); h != 0 || z != 2 {
		t.Fatalf("SharedHost %d, ZoneShort %d; want 0, 2", h, z)
	}
	got := moves()
	slices.SortFunc(got, func(a, b reconciler.Placement) int { return int(a.Repo - b.Repo) })
	want2 := []reconciler.Placement{{Repo: transport.RepoID(s.repoA), Node: "n6"}, {Repo: transport.RepoID(s.repoB), Node: "n6"}}
	if !slices.Equal(got, want2) {
		t.Fatalf("zone moves = %v, want %v", got, want2)
	}
}

// Space moves (migration 0024): a node more than rebalance_threshold above the cluster's mean
// disk use gives repos to nodes that stay at or below it, never narrowing a repo's spread, and
// FinishSeed then retires the replica on the full node.
func TestSpaceMoves(t *testing.T) {
	db := srv.NewDB(t)
	s := seedData(t, db)
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := db.Super.Exec(ctx(t), sql, args...); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	addNode := func(id, host string, used int64) {
		t.Helper()
		exec(`INSERT INTO nodes (id, control_addr, bulk_addr, state, last_heartbeat, capacity_bytes, used_bytes, host)
			VALUES ($1, $1 || ':1', $1 || ':2', 'active', now(), 1000, $2, $3)`, id, used, host)
	}
	var repoC, repoD int64
	if err := db.Super.QueryRow(ctx(t), `INSERT INTO repos (org_id, path) VALUES ($1, 'a/three') RETURNING id`, s.orgA).Scan(&repoC); err != nil {
		t.Fatal(err)
	}
	if err := db.Super.QueryRow(ctx(t), `INSERT INTO repos (org_id, path) VALUES ($1, 'a/four') RETURNING id`, s.orgA).Scan(&repoD); err != nil {
		t.Fatal(err)
	}
	// Mean use is 1600/4000 = 0.4; n1 at 0.9 is full by 500 bytes. n4 shares a host with n2.
	addNode("n1", "", 900)
	addNode("n2", "h2", 300)
	addNode("n3", "", 300)
	addNode("n4", "h2", 100)
	exec(`UPDATE repos SET generation = 3`)
	for _, r := range []struct {
		repo  int64
		bytes any
	}{{s.repoA, 300}, {s.repoB, nil}, {repoC, 600}, {repoD, 50}} {
		// Only n2 has measured each: a repo's size is its largest replica's.
		exec(`INSERT INTO replicas (repo_id, node_id, state, applied_generation, bytes) VALUES
			($1, 'n1', 'healthy', 3, NULL), ($1, 'n2', 'healthy', 3, $2), ($1, 'n3', 'healthy', 3, NULL)`, r.repo, r.bytes)
	}

	rs := store.ReconcilerStore{Pool: db.Pool(t, "gitdb_reconciler")}
	const alive = time.Minute
	moves := func(threshold float64) []reconciler.Placement {
		t.Helper()
		got, err := rs.AddSpaceMoves(ctx(t), threshold, 2, alive, 10)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}

	if got := moves(0); len(got) != 0 {
		t.Fatalf("threshold 0 moved %v", got)
	}
	// n4 is the only node without the repos, and on n2's host: each move would put two
	// replicas on h2.
	if got := moves(0.1); len(got) != 0 {
		t.Fatalf("moved onto a shared host: %v", got)
	}

	// On a host of its own, n4 takes A (300 bytes: n4 ends at 0.4, the mean). C (600) is more
	// than n1's excess, B has no size yet, and D no longer fits on n4.
	exec(`UPDATE nodes SET host = 'h4' WHERE id = 'n4'`)
	want := []reconciler.Placement{{Repo: transport.RepoID(s.repoA), Node: "n4"}}
	if got := moves(0.1); !slices.Equal(got, want) {
		t.Fatalf("moves = %v, want %v", got, want)
	}
	// In flight, n1 counts as 300 lighter and n4 as 300 heavier: nothing more moves.
	if got := moves(0.1); len(got) != 0 {
		t.Fatalf("second round moved %v", got)
	}

	// Seeded: n4 turns healthy and n1's replica of A goes, not the worst-placed one.
	exec(`UPDATE replicas SET applied_generation = 3 WHERE node_id = 'n4'`)
	if ok, err := rs.FinishSeed(ctx(t), transport.RepoID(s.repoA), "n4", 3); err != nil || !ok {
		t.Fatalf("FinishSeed: %v, %v", ok, err)
	}
	var moveFrom *string
	if err := db.Super.QueryRow(ctx(t), `SELECT move_from FROM replicas WHERE repo_id = $1 AND node_id = 'n4'`, s.repoA).Scan(&moveFrom); err != nil {
		t.Fatal(err)
	}
	if moveFrom != nil {
		t.Errorf("move_from = %q after the seed finished, want NULL", *moveFrom)
	}
	rows, err := db.Super.Query(ctx(t), `SELECT node_id, state FROM replicas WHERE repo_id = $1`, s.repoA)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for rows.Next() {
		var n, st string
		if err := rows.Scan(&n, &st); err != nil {
			t.Fatal(err)
		}
		got[n] = st
	}
	rows.Close()
	if want := map[string]string{"n1": "removing", "n2": "healthy", "n3": "healthy", "n4": "healthy"}; !mapsEqual(got, want) {
		t.Fatalf("replicas = %v, want %v", got, want)
	}
}

func mapsEqual(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}

// M5.S1: a repo below replication_factor with every replica on an active node is raised to
// it; one node alone adds nothing; a repo with a replica on a dead node is left to
// AddReplacements; a repo without a healthy source can't be seeded and is skipped.
func TestAddMissingReplicas(t *testing.T) {
	db := srv.NewDB(t)
	s := seedData(t, db)
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := db.Super.Exec(ctx(t), sql, args...); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	addNode := func(id, state string) {
		t.Helper()
		exec(`INSERT INTO nodes (id, control_addr, bulk_addr, state, last_heartbeat, capacity_bytes, host)
			VALUES ($1, $1 || ':1', $1 || ':2', $2, now(), 100, $1)`, id, state)
	}
	rs := store.ReconcilerStore{Pool: db.Pool(t, "gitdb_reconciler")}
	add := func() []reconciler.Placement {
		t.Helper()
		got, err := rs.AddMissingReplicas(ctx(t), 3, 4, time.Minute, 10)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	exec(`UPDATE repos SET generation = 2`)
	addNode("n1", "active")
	exec(`INSERT INTO replicas (repo_id, node_id, state, applied_generation) VALUES ($1, 'n1', 'healthy', 2), ($2, 'n1', 'healing', 0)`, s.repoA, s.repoB)
	if got := add(); len(got) != 0 {
		t.Fatalf("one node: placed %v", got)
	}
	addNode("n2", "active")
	addNode("n3", "active")
	addNode("n4", "dead")
	got := add()
	slices.SortFunc(got, func(a, b reconciler.Placement) int { return strings.Compare(string(a.Node), string(b.Node)) })
	want := []reconciler.Placement{{Repo: transport.RepoID(s.repoA), Node: "n2"}, {Repo: transport.RepoID(s.repoA), Node: "n3"}}
	if !slices.Equal(got, want) {
		t.Fatalf("placed %v, want %v (repo B has no healthy source)", got, want)
	}
	if got := add(); len(got) != 0 {
		t.Fatalf("seeds in flight count: placed %v again", got)
	}
	// A replica on a dead node is AddReplacements' work.
	exec(`DELETE FROM replicas WHERE repo_id = $1 AND node_id IN ('n2', 'n3')`, s.repoA)
	exec(`INSERT INTO replicas (repo_id, node_id, state, applied_generation) VALUES ($1, 'n4', 'healthy', 2)`, s.repoA)
	if got := add(); len(got) != 0 {
		t.Fatalf("dead replica: placed %v", got)
	}
}
