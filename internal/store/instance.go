package store

import (
	"context"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/hyperspike/gitdb/internal/adminapi"
	"github.com/hyperspike/gitdb/internal/auth"
)

// ReadOnlyCache answers whether gitdb is read-only (migration 0046), from
// gitdb.instance_read_only, at most once per TTL. The router refuses writes with it before they
// send objects to the nodes, and the reconciler pauses its loops that change repos; the ref CAS
// reads the row itself, so a cached answer only delays a refusal. A failed read keeps the last
// answer.
type ReadOnlyCache struct {
	pool *pgxpool.Pool
	ttl  time.Duration

	mu     sync.Mutex
	at     time.Time
	reason string
	on     bool
}

// NewReadOnlyCache reads through pool (as gitdb_router or gitdb_reconciler); ttl 0 reads every
// time.
func NewReadOnlyCache(pool *pgxpool.Pool, ttl time.Duration) *ReadOnlyCache {
	return &ReadOnlyCache{pool: pool, ttl: ttl}
}

// ReadOnly returns the reason and true while gitdb is read-only.
func (c *ReadOnlyCache) ReadOnly(ctx context.Context) (string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.ttl > 0 && !c.at.IsZero() && time.Since(c.at) < c.ttl {
		return c.reason, c.on
	}
	reason, on, err := InstanceReadOnly(ctx, c.pool)
	if err != nil {
		return c.reason, c.on
	}
	c.at, c.reason, c.on = time.Now(), reason, on
	return reason, on
}

// InstanceReadOnly reads gitdb.instance_read_only: the reason and true while read-only.
func InstanceReadOnly(ctx context.Context, q Querier) (string, bool, error) {
	var reason *string
	if err := q.QueryRow(ctx, `SELECT gitdb.instance_read_only()`).Scan(&reason); err != nil {
		return "", false, err
	}
	if reason == nil {
		return "", false, nil
	}
	return *reason, true, nil
}

// SetInstanceReadOnly is gitdb-admin's: it turns the switch on or off as the migrator, recording
// by. Off clears only what source turned on, unless force.
func SetInstanceReadOnly(ctx context.Context, q Querier, on bool, reason, source, by string, force bool) (adminapi.Instance, error) {
	var m adminapi.Instance
	var since *time.Time
	err := q.QueryRow(ctx, `SELECT read_only, reason, source, set_by, since FROM gitdb.set_instance_read_only($1, $2, $3, $4, $5)`,
		on, reason, source, by, force).Scan(&m.ReadOnly, &m.Reason, &m.Source, &m.SetBy, &since)
	if since != nil {
		m.Since = *since
	}
	return m, adminErr(err)
}

// SetReadOnly implements adminapi.Store.
func (s AdminStore) SetReadOnly(ctx context.Context, actor *auth.Principal, on bool, reason, source string, force bool) (adminapi.Instance, error) {
	var m adminapi.Instance
	var since *time.Time
	err := s.Pool.QueryRow(ctx, `SELECT read_only, reason, source, set_by, since FROM gitdb.admin_set_read_only($1, $2, $3, $4, $5, $6)`,
		actor.ID, cred(actor), on, reason, source, force).Scan(&m.ReadOnly, &m.Reason, &m.Source, &m.SetBy, &since)
	if since != nil {
		m.Since = *since
	}
	return m, adminErr(err)
}

// Instance implements adminapi.Store.
func (s AdminStore) Instance(ctx context.Context, actor *auth.Principal) (adminapi.Instance, error) {
	var m adminapi.Instance
	var since *time.Time
	var minBin *int32
	err := s.Pool.QueryRow(ctx, `SELECT read_only, reason, source, set_by, since, schema_version, min_binary
		FROM gitdb.admin_instance($1, $2)`, actor.ID, cred(actor)).
		Scan(&m.ReadOnly, &m.Reason, &m.Source, &m.SetBy, &since, &m.SchemaVersion, &minBin)
	if since != nil {
		m.Since = *since
	}
	if minBin != nil {
		m.MinBinary = *minBin
	}
	return m, adminErr(err)
}

// InstanceMode reads the switch, for gitdb-admin readonly status (as the migrator).
func InstanceMode(ctx context.Context, q Querier) (adminapi.Instance, error) {
	var m adminapi.Instance
	var since *time.Time
	err := q.QueryRow(ctx, `SELECT read_only, reason, source, set_by, since FROM gitdb.instance_mode()`).
		Scan(&m.ReadOnly, &m.Reason, &m.Source, &m.SetBy, &since)
	if since != nil {
		m.Since = *since
	}
	return m, err
}
