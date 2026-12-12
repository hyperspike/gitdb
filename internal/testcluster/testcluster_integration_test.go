//go:build integration

package testcluster

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"io"
	"os"
	"testing"
	"time"

	"github.com/hyperspike/gitdb/internal/tee"
	"github.com/hyperspike/gitdb/internal/transport"
)

func TestMain(m *testing.M) { os.Exit(Main(m)) }

func tctx(t *testing.T) context.Context {
	c, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	t.Cleanup(cancel)
	return c
}

// Every node registers itself, and the router's registry can reach each one.
func TestClusterUp(t *testing.T) {
	c := New(t, Options{Nodes: 3, Routers: 1, Reconciler: true})
	var n int
	if err := c.DB.Super.QueryRow(tctx(t), `SELECT count(*) FROM nodes WHERE state = 'active'`).Scan(&n); err != nil || n != 3 {
		t.Fatalf("active nodes = %d, %v", n, err)
	}
	for _, id := range c.Nodes() {
		if g, err := c.Client(0, id).Apply(tctx(t), 1, 1); err != nil || g != 1 {
			t.Fatalf("%s: apply = %d, %v", id, g, err)
		}
	}
}

// M0 exit: a no-op control RPC, and a 1 GiB Prepare teed to 3 nodes through NodeClient with
// the router-wide budget returned in full afterwards.
func TestControlAndBulkThroughTee(t *testing.T) {
	c := New(t, Options{Nodes: 3, Routers: 1})
	cx := tctx(t)
	size := int64(1 << 30)
	if testing.Short() {
		size = 64 << 20
	}
	var reps []tee.Replica
	for _, id := range c.Nodes() {
		cl := c.Client(0, id)
		if err := cl.Promote(cx, 1, transport.TxID{1}); err != nil { // no-op control RPC
			t.Fatalf("%s: promote: %v", id, err)
		}
		w, err := cl.Prepare(cx, transport.PrepareHeader{Repo: 1, Tx: transport.TxID{2}, ObjectFormat: "sha1"})
		if err != nil {
			t.Fatal(err)
		}
		reps = append(reps, tee.Replica{ID: id, W: w})
	}
	budget := tee.NewBudget(64 << 20)
	tr, err := tee.New(tee.Config{ChunkSize: 1 << 20, ReplicaBuffer: 8 << 20, DropAfter: 30 * time.Second, AdmissionWait: 10 * time.Second}, budget)
	if err != nil {
		t.Fatal(err)
	}
	h := sha256.New()
	src := io.TeeReader(io.LimitReader(rand.Reader, size), h)
	res, err := tr.Run(cx, src, reps, 2)
	if err != nil {
		t.Fatal(err)
	}
	if res.Size != size || !bytes.Equal(res.SHA256, h.Sum(nil)) || res.Prepared != 3 {
		t.Fatalf("result: size %d, prepared %d, hash match %v", res.Size, res.Prepared, bytes.Equal(res.SHA256, h.Sum(nil)))
	}
	for _, r := range res.Replicas {
		if r.Err != nil || !bytes.Equal(r.Prepared.SHA256, res.SHA256) {
			t.Fatalf("replica %s: %v", r.ID, r.Err)
		}
	}
	if n := budget.InUse(); n != 0 {
		t.Fatalf("budget still holds %d bytes", n)
	}
}

func TestPartitionAndHeal(t *testing.T) {
	c := New(t, Options{Nodes: 2, Routers: 1})
	c.Partition("n1")
	if _, err := c.Client(0, "n1").Apply(tctx(t), 1, 1); !errors.Is(err, transport.ErrUnavailable) {
		t.Fatalf("partitioned: %v", err)
	}
	if _, err := c.Client(0, "n2").Apply(tctx(t), 1, 1); err != nil {
		t.Fatalf("other node: %v", err)
	}
	c.Heal("n1")
	if _, err := c.Client(0, "n1").Apply(tctx(t), 1, 1); err != nil {
		t.Fatalf("healed: %v", err)
	}
}

// Kill drops the node at once; Restart brings it back on the same addresses, so the router's
// existing client reconnects.
func TestKillRestart(t *testing.T) {
	c := New(t, Options{Nodes: 1, Routers: 1})
	cl := c.Client(0, "n1")
	c.Kill("n1")
	if _, err := cl.Apply(tctx(t), 1, 1); !errors.Is(err, transport.ErrUnavailable) {
		t.Fatalf("killed node: %v", err)
	}
	c.Restart("n1")
	if g, err := applyEventually(t, cl, 2); err != nil || g != 2 {
		t.Fatalf("restarted: %d, %v", g, err)
	}
}

// The history trigger records every applied_generation change, so a regression fails Check.
func TestHistoryRecordsRegression(t *testing.T) {
	c := New(t, Options{})
	cx := tctx(t)
	seedReplica(t, c)
	for _, g := range []int{1, 2, 1} {
		if _, err := c.DB.Super.Exec(cx, `UPDATE replicas SET applied_generation = $1`, g); err != nil {
			t.Fatal(err)
		}
	}
	h, err := c.history(cx)
	if err != nil || len(h) != 3 || h[2].From != 2 || h[2].To != 1 {
		t.Fatalf("history = %+v, %v", h, err)
	}
	// Undo the regression's effect on the final check: drop the recorded history.
	if _, err := c.DB.Super.Exec(cx, `TRUNCATE gitdb_test.replica_history`); err != nil {
		t.Fatal(err)
	}
}

func seedReplica(t *testing.T, c *Cluster) {
	t.Helper()
	_, err := c.DB.Super.Exec(tctx(t), `
		INSERT INTO orgs (id, name) VALUES (1, 'o');
		INSERT INTO repos (id, org_id, path, generation) VALUES (1, 1, 'o/r', 2);
		INSERT INTO nodes (id, control_addr, bulk_addr, state, last_heartbeat, capacity_bytes)
		  VALUES ('x1', 'c', 'b', 'active', now(), 1) ON CONFLICT DO NOTHING;
		INSERT INTO replicas (repo_id, node_id, state, applied_generation) VALUES (1, 'x1', 'healthy', 0);`)
	if err != nil {
		t.Fatal(err)
	}
}

// applyEventually retries Apply while the client reconnects after a restart (gRPC backs off
// between dials; the router's own retries arrive in M1).
func applyEventually(t *testing.T, cl transport.NodeClient, g transport.Generation) (transport.Generation, error) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for {
		got, err := cl.Apply(tctx(t), 1, g)
		if !errors.Is(err, transport.ErrUnavailable) || time.Now().After(deadline) {
			return got, err
		}
		time.Sleep(50 * time.Millisecond)
	}
}
