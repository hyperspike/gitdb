package transport

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
)

type fakeClient struct{ NodeClient }

func (fakeClient) Close() error { return nil }

// A node that registered after the last refresh is found by refreshing on the miss; misses
// for nodes that don't exist refresh at most once per missRefreshEvery.
func TestRegistryRefreshesOnMiss(t *testing.T) {
	var (
		nodes []NodeAddr
		calls atomic.Int32
	)
	r := NewRegistry(func(context.Context) ([]NodeAddr, error) {
		calls.Add(1)
		return nodes, nil
	}, func(NodeAddr) (NodeClient, error) { return fakeClient{}, nil })
	if err := r.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	nodes = append(nodes, NodeAddr{ID: "n4", ControlAddr: "a", BulkAddr: "b"})
	if _, err := r.Get("n4"); err != nil {
		t.Fatalf("Get of a node that joined since the refresh: %v", err)
	}
	before := calls.Load()
	for range 5 {
		if _, err := r.Get("n9"); !errors.Is(err, ErrUnknownNode) {
			t.Fatalf("Get of a node that doesn't exist: %v", err)
		}
	}
	if n := calls.Load() - before; n > 1 {
		t.Fatalf("%d refreshes for repeated misses, want at most 1", n)
	}
}
