//go:build integration

package store_test

import (
	"os"
	"path/filepath"
	"regexp"
	"testing"

	"github.com/hyperspike/gitdb/internal/store/db"
)

var queryName = regexp.MustCompile(`(?m)^-- name: (\w+) :\w+\s*$`)

// Stands in for sqlc's db-prepare vet rule: every query in internal/store/queries prepares
// against the migrated schema.
func TestQueriesPrepare(t *testing.T) {
	d := srv.NewDB(t)
	files, err := filepath.Glob(filepath.Join("queries", "*.sql"))
	if err != nil || len(files) == 0 {
		t.Fatalf("no query files: %v", err)
	}
	conn := d.Conn(t, "postgres")
	for _, f := range files {
		body, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		locs := queryName.FindAllSubmatchIndex(body, -1)
		for i, loc := range locs {
			end := len(body)
			if i+1 < len(locs) {
				end = locs[i+1][0]
			}
			name := string(body[loc[2]:loc[3]])
			sql := regexp.MustCompile(`@(\w+)`).ReplaceAllStringFunc(string(body[loc[1]:end]), func(string) string { return "NULL" })
			t.Run(name, func(t *testing.T) {
				if _, err := conn.Prepare(ctx(t), "", sql); err != nil {
					t.Errorf("%s: %v", name, err)
				}
			})
		}
	}
}

// The node queries run as the node's own login, under the per-node policy.
func TestNodeQueries(t *testing.T) {
	d := srv.NewDB(t)
	q := db.New(d.Pool(t, d.CreateNodeLogin(t, "q1")))

	st, err := q.RegisterNode(ctx(t), db.RegisterNodeParams{ID: "q1", ControlAddr: "c:1", BulkAddr: "b:1", CapacityBytes: 100,
		Zone: "z1", Host: "h1"})
	if err != nil || st != "active" {
		t.Fatalf("register: %q, %v", st, err)
	}
	// Re-registering without a domain keeps the row's (gitdb-operator's, on Kubernetes).
	if _, err := q.RegisterNode(ctx(t), db.RegisterNodeParams{ID: "q1", ControlAddr: "c:1", BulkAddr: "b:1", CapacityBytes: 100}); err != nil {
		t.Fatal(err)
	}
	var zone, host string
	if err := d.Super.QueryRow(ctx(t), `SELECT zone, host FROM nodes WHERE id = 'q1'`).Scan(&zone, &host); err != nil || zone+"/"+host != "z1/h1" {
		t.Fatalf("domain after re-register = %s/%s, %v; want z1/h1 kept", zone, host, err)
	}
	if _, err := q.RegisterNode(ctx(t), db.RegisterNodeParams{ID: "other", ControlAddr: "c", BulkAddr: "b", CapacityBytes: 1}); err == nil {
		t.Fatal("node registered another node's id")
	}
	if _, err := d.Super.Exec(ctx(t), `UPDATE nodes SET state = 'dead' WHERE id = 'q1'`); err != nil {
		t.Fatal(err)
	}
	st, err = q.RegisterNode(ctx(t), db.RegisterNodeParams{ID: "q1", ControlAddr: "c:2", BulkAddr: "b:2", CapacityBytes: 100})
	if err != nil || st != "dead" {
		t.Fatalf("re-register after dead: %q, %v; want it to stay dead", st, err)
	}
	st, err = q.Heartbeat(ctx(t), db.HeartbeatParams{ID: "q1", UsedBytes: 7, ActiveUploadPacks: 1, BulkQueueDepth: 2})
	if err != nil || st != "dead" {
		t.Fatalf("heartbeat: %q, %v", st, err)
	}
	nodes, err := q.ListNodes(ctx(t))
	if err != nil || len(nodes) != 1 || nodes[0].UsedBytes != 7 || nodes[0].ControlAddr != "c:2" {
		t.Fatalf("list: %+v, %v", nodes, err)
	}
}
