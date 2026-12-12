package router

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"sync"
	"time"

	"github.com/jonboulle/clockwork"
	"github.com/prometheus/client_golang/prometheus"

	"github.com/hyperspike/gitdb/internal/transport"
)

// Circuit breakers (M2.L2, design §7.1). Each router keeps one per node. breaker_failures
// consecutive RPC failures or timeouts open it. After breaker_cooldown it is half-open: one
// caller gets the node as a probe, and the probe's outcome closes or reopens it. While open,
// this router treats the node as if its heartbeat were stale. Breakers are local and advisory:
// nothing here writes to PostgreSQL.

type breakerState int

const (
	breakerClosed breakerState = iota
	breakerOpen
	breakerHalfOpen // cooldown passed, probe in flight
)

type breaker struct {
	state    breakerState
	failures int
	openedAt time.Time
	probeAt  time.Time
}

type breakers struct {
	threshold int
	cooldown  time.Duration
	clock     clockwork.Clock

	mu sync.Mutex
	m  map[transport.NodeID]*breaker

	transitions *prometheus.CounterVec
	open        prometheus.Gauge
}

func newBreakers(threshold int, cooldown time.Duration, clock clockwork.Clock) *breakers {
	return &breakers{
		threshold: threshold, cooldown: cooldown, clock: clock, m: map[transport.NodeID]*breaker{},
		transitions: prometheus.NewCounterVec(prometheus.CounterOpts{Name: "gitdb_router_breaker_transitions_total",
			Help: "Circuit breaker state changes in this router (design §7.1)."}, []string{"to"}),
		open: prometheus.NewGauge(prometheus.GaugeOpts{Name: "gitdb_router_breakers_open",
			Help: "Nodes whose circuit breaker in this router is open or half-open."}),
	}
}

func (b *breakers) enabled() bool { return b != nil && b.threshold > 0 }

// usable reports whether selection may pick the node: closed, or open with the cooldown over
// and no probe in flight. It doesn't claim the probe; Get does.
func (b *breakers) usable(id transport.NodeID) bool {
	if !b.enabled() {
		return true
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	s := b.m[id]
	if s == nil || s.state == breakerClosed {
		return true
	}
	return b.probeDue(s)
}

// probeDue: open past the cooldown, or a probe was handed out a cooldown ago and never
// reported (its caller didn't use the client).
func (b *breakers) probeDue(s *breaker) bool {
	switch s.state {
	case breakerOpen:
		return b.clock.Since(s.openedAt) >= b.cooldown
	case breakerHalfOpen:
		return b.clock.Since(s.probeAt) >= b.cooldown
	}
	return true
}

// acquire is called when a client for the node is about to be used. In the half-open window
// exactly one caller wins the probe.
func (b *breakers) acquire(id transport.NodeID) error {
	if !b.enabled() {
		return nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	s := b.m[id]
	switch {
	case s == nil || s.state == breakerClosed:
		return nil
	case b.probeDue(s):
		s.state, s.probeAt = breakerHalfOpen, b.clock.Now()
		b.transitions.WithLabelValues("half_open").Inc()
		return nil
	default:
		return fmt.Errorf("%w: circuit breaker open for %s", transport.ErrUnavailable, id)
	}
}

// record takes one RPC outcome. Only failures that say something about the node or the path
// to it count: unavailability and timeouts. A conflict or a rejection is a healthy node
// answering.
func (b *breakers) record(id transport.NodeID, err error) {
	if !b.enabled() {
		return
	}
	failed := countsAgainstNode(err)
	if err != nil && !failed && errors.Is(err, context.Canceled) {
		return // the caller gave up; says nothing either way
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	s := b.m[id]
	if s == nil {
		if !failed {
			return
		}
		s = &breaker{}
		b.m[id] = s
	}
	if !failed {
		if s.state != breakerClosed {
			b.open.Dec()
			b.transitions.WithLabelValues("closed").Inc()
		}
		s.state, s.failures = breakerClosed, 0
		return
	}
	s.failures++
	switch {
	case s.state == breakerHalfOpen:
		s.state, s.openedAt = breakerOpen, b.clock.Now()
		b.transitions.WithLabelValues("open").Inc()
	case s.state == breakerClosed && s.failures >= b.threshold:
		s.state, s.openedAt = breakerOpen, b.clock.Now()
		b.open.Inc()
		b.transitions.WithLabelValues("open").Inc()
	}
}

func countsAgainstNode(err error) bool {
	return err != nil && (errors.Is(err, transport.ErrUnavailable) ||
		errors.Is(err, context.DeadlineExceeded) || errors.Is(err, os.ErrDeadlineExceeded))
}

// breakerNodes wraps Nodes so every client it hands out reports to the breakers.
type breakerNodes struct {
	inner Nodes
	b     *breakers
}

func (n breakerNodes) Get(id transport.NodeID) (transport.NodeClient, error) {
	cl, err := n.inner.Get(id)
	if err != nil {
		return nil, err
	}
	if err := n.b.acquire(id); err != nil {
		return nil, err
	}
	return breakerClient{NodeClient: cl, b: n.b}, nil
}

// breakerClient records the outcome of each call. Streaming calls are recorded when the
// stream opens.
type breakerClient struct {
	transport.NodeClient
	b *breakers
}

func (c breakerClient) rec(err error) error { c.b.record(c.ID(), err); return err }

func (c breakerClient) Promote(ctx context.Context, repo transport.RepoID, tx transport.TxID) error {
	return c.rec(c.NodeClient.Promote(ctx, repo, tx))
}

func (c breakerClient) Abort(ctx context.Context, repo transport.RepoID, tx transport.TxID) error {
	return c.rec(c.NodeClient.Abort(ctx, repo, tx))
}

func (c breakerClient) Apply(ctx context.Context, repo transport.RepoID, gen transport.Generation) (transport.Generation, error) {
	g, err := c.NodeClient.Apply(ctx, repo, gen)
	return g, c.rec(err)
}

func (c breakerClient) RunHooks(ctx context.Context, req transport.HookRequest) (transport.HookResult, error) {
	res, err := c.NodeClient.RunHooks(ctx, req)
	return res, c.rec(err)
}

func (c breakerClient) Prepare(ctx context.Context, hdr transport.PrepareHeader) (transport.PackWriter, error) {
	w, err := c.NodeClient.Prepare(ctx, hdr)
	return w, c.rec(err)
}

func (c breakerClient) UploadPack(ctx context.Context, hdr transport.UploadPackHeader) (io.ReadWriteCloser, error) {
	s, err := c.NodeClient.UploadPack(ctx, hdr)
	return s, c.rec(err)
}

// Close is a no-op: the registry owns the underlying client.
func (c breakerClient) Close() error { return nil }
