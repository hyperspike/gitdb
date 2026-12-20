package transport

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"sync"
	"time"
)

// NodeAddr is where to reach a node: its control and bulk listeners (design §10.1), and its
// read listener for the public git API (M5.R1), empty on a node without one.
type NodeAddr struct {
	ID          NodeID
	ControlAddr string
	BulkAddr    string
	ReadAddr    string
}

// Dialer creates a client for one node. transport/grpc provides one; tests wrap it with the
// faulty decorator.
type Dialer func(NodeAddr) (NodeClient, error)

// Source lists the nodes to connect to; in services it reads the nodes table.
type Source func(context.Context) ([]NodeAddr, error)

// Registry maps node ids to clients, refreshed from a Source. It redials a node whose
// addresses changed and closes clients of nodes that disappeared.
type Registry struct {
	dial   Dialer
	source Source

	mu      sync.RWMutex
	clients map[NodeID]NodeClient
	addrs   map[NodeID]NodeAddr

	missMu   sync.Mutex
	lastMiss time.Time // the last refresh a miss caused
}

// missRefreshEvery limits the refreshes that misses cause.
const missRefreshEvery = time.Second

// NewRegistry returns an empty registry. Call Refresh to populate it.
func NewRegistry(source Source, dial Dialer) *Registry {
	return &Registry{dial: dial, source: source, clients: map[NodeID]NodeClient{}, addrs: map[NodeID]NodeAddr{}}
}

// Refresh reconciles the clients with the source. A node that fails to dial is left out and
// reported; the others are still updated.
func (r *Registry) Refresh(ctx context.Context) error {
	want, err := r.source(ctx)
	if err != nil {
		return fmt.Errorf("transport: list nodes: %w", err)
	}
	seen := make(map[NodeID]bool, len(want))
	var errs, closeErrs []error
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, a := range want {
		seen[a.ID] = true
		if old, ok := r.addrs[a.ID]; ok && old == a {
			continue
		}
		if c, ok := r.clients[a.ID]; ok {
			closeErrs = append(closeErrs, c.Close())
			delete(r.clients, a.ID)
			delete(r.addrs, a.ID)
		}
		c, err := r.dial(a)
		if err != nil {
			errs = append(errs, fmt.Errorf("dial %s: %w", a.ID, err))
			continue
		}
		r.clients[a.ID], r.addrs[a.ID] = c, a
	}
	for id, c := range r.clients {
		if !seen[id] {
			closeErrs = append(closeErrs, c.Close())
			delete(r.clients, id)
			delete(r.addrs, id)
		}
	}
	return errors.Join(append(errs, closeErrs...)...)
}

// Get returns the client for a node. A node it doesn't know may have registered since the
// last refresh (placement reads the nodes table directly), so a miss refreshes once, at most
// every missRefreshEvery, before giving up (found in the M4.G1 rehearsal: a repo created just
// after a node joined failed with "unknown node").
func (r *Registry) Get(id NodeID) (NodeClient, error) {
	if c, ok := r.lookup(id); ok {
		return c, nil
	}
	r.missMu.Lock()
	if time.Since(r.lastMiss) >= missRefreshEvery {
		r.lastMiss = time.Now()
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		_ = r.Refresh(ctx) // a node that fails to dial stays unknown, below
		cancel()
	}
	r.missMu.Unlock()
	if c, ok := r.lookup(id); ok {
		return c, nil
	}
	return nil, fmt.Errorf("%w %s", ErrUnknownNode, id)
}

func (r *Registry) lookup(id NodeID) (NodeClient, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	c, ok := r.clients[id]
	return c, ok
}

// IDs returns the known node ids, sorted.
func (r *Registry) IDs() []NodeID {
	r.mu.RLock()
	defer r.mu.RUnlock()
	ids := make([]NodeID, 0, len(r.clients))
	for id := range r.clients {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	return ids
}

// Close closes every client.
func (r *Registry) Close() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	var errs []error
	for id, c := range r.clients {
		errs = append(errs, c.Close())
		delete(r.clients, id)
		delete(r.addrs, id)
	}
	return errors.Join(errs...)
}
