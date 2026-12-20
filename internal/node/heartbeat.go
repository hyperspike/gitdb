package node

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/jonboulle/clockwork"

	"github.com/hyperspike/gitdb/internal/failpoint"
	"github.com/hyperspike/gitdb/internal/store/db"
)

// Registrar is the part of the store the heartbeat uses. *db.Queries satisfies it; the node
// runs it as its own login node_<id>, so RLS limits it to its own row (design §11.7).
type Registrar interface {
	RegisterNode(ctx context.Context, arg db.RegisterNodeParams) (string, error)
	Heartbeat(ctx context.Context, arg db.HeartbeatParams) (string, error)
}

// Load is the advisory load a node reports with each heartbeat (design §7.1).
type Load struct {
	CapacityBytes, UsedBytes        int64
	ActiveUploadPacks, BulkQueueLen int32
}

// Heartbeater registers the node and updates its nodes row every interval (design §7.1). It
// runs on the control plane, off any bulk-plane lock or queue, so a node busy with Prepares
// doesn't miss beats and look dead.
type Heartbeater struct {
	ID                    string
	ControlAddr, BulkAddr string
	// ReadAddr is the public API's read listener (M5.R1); empty when the node serves none.
	ReadAddr string
	// Zone and Host are written at registration when set (design §7, "Placement").
	Zone, Host string
	Store      Registrar
	Clock      clockwork.Clock
	Interval   time.Duration
	Load       func() (Load, error)
	Log        *slog.Logger

	mu     sync.Mutex
	state  string
	lastOK time.Time
}

// Register inserts or updates the node's row and returns its state. A node marked dead stays
// dead: only an operator brings it back.
func (h *Heartbeater) Register(ctx context.Context) (string, error) {
	l, err := h.Load()
	if err != nil {
		return "", fmt.Errorf("node: measure load: %w", err)
	}
	st, err := h.Store.RegisterNode(ctx, db.RegisterNodeParams{
		ID: h.ID, ControlAddr: h.ControlAddr, BulkAddr: h.BulkAddr, ReadAddr: h.ReadAddr, CapacityBytes: l.CapacityBytes,
		Zone: h.Zone, Host: h.Host,
	})
	if err != nil {
		return "", fmt.Errorf("node: register: %w", err)
	}
	h.ok(st)
	return st, nil
}

func (h *Heartbeater) ok(state string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.state, h.lastOK = state, h.Clock.Now()
}

// Status returns the node's state as of the last successful write, and when that was.
func (h *Heartbeater) Status() (string, time.Time) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.state, h.lastOK
}

// Run beats every interval until ctx ends. A failed beat is logged and retried on the next
// tick; the router's heartbeat_ttl decides what a run of failures means.
func (h *Heartbeater) Run(ctx context.Context) error {
	t := h.Clock.NewTicker(h.Interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-t.Chan():
		}
		if err := h.beat(ctx); err != nil {
			if errors.Is(err, failpoint.ErrCrashed) || ctx.Err() != nil {
				return err
			}
			h.Log.WarnContext(ctx, "heartbeat failed", "err", err)
		}
	}
}

func (h *Heartbeater) beat(ctx context.Context) error {
	if err := failpoint.Inject(failpoint.WithScope(ctx, h.ID), failpoint.NodeHeartbeat); err != nil {
		return err
	}
	l, err := h.Load()
	if err != nil {
		return err
	}
	st, err := h.Store.Heartbeat(ctx, db.HeartbeatParams{
		ID: h.ID, UsedBytes: l.UsedBytes, ActiveUploadPacks: l.ActiveUploadPacks, BulkQueueDepth: l.BulkQueueLen,
	})
	if err != nil {
		return err
	}
	h.ok(st)
	return nil
}
