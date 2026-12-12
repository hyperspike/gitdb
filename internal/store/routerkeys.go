package store

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/hyperspike/gitdb/internal/keys"
)

// RotateRouterKeys implements reconciler.Store (M2.C5, design §10.3). It deletes keys past
// not_after and, when the newest key will have signed for a full rotation period within lead,
// adds one that starts signing lead from now. lead gives every router time to load the new key
// before any router signs with it. A key verifies until one rotation after its successor
// starts, so tokens signed just before a rotation stay valid (F29). Times are PostgreSQL's.
func (s ReconcilerStore) RotateRouterKeys(ctx context.Context, rotation, lead time.Duration,
	newKey func(context.Context) (kid string, wrapped []byte, err error)) (added bool, deleted int64, err error) {
	err = pgx.BeginTxFunc(ctx, s.Pool, pgx.TxOptions{}, func(tx pgx.Tx) error {
		// One rotator at a time, even across a leadership handover.
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext('gitdb.router_keys'))`); err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `DELETE FROM router_keys WHERE not_after <= now()`)
		if err != nil {
			return err
		}
		deleted = tag.RowsAffected()
		var due bool
		if err := tx.QueryRow(ctx, `SELECT coalesce(max(not_before) + $1 * interval '1 microsecond'
			<= now() + $2 * interval '1 microsecond', true) FROM router_keys`,
			rotation.Microseconds(), lead.Microseconds()).Scan(&due); err != nil {
			return err
		}
		if !due {
			return nil
		}
		kid, wrapped, err := newKey(ctx)
		if err != nil {
			return err
		}
		// The new key starts at max(now() + lead, the newest key's start + rotation), so a
		// late pass doesn't shorten the previous key's period, and verifies for two periods.
		_, err = tx.Exec(ctx, `
			INSERT INTO router_keys (kid, secret_wrapped, not_before, not_after)
			SELECT $1, $2, start, start + 2 * $3 * interval '1 microsecond'
			  FROM (SELECT greatest(now() + $4 * interval '1 microsecond',
			                        coalesce(max(not_before) + $3 * interval '1 microsecond', now())) AS start
			          FROM router_keys) s`, kid, wrapped, rotation.Microseconds(), lead.Microseconds())
		added = err == nil
		return err
	})
	return added, deleted, err
}

// LoadRouterKeys reads the keys that still verify and unwraps them with the platform KEK
// (design §11.8). Routers call it every minute.
func LoadRouterKeys(ctx context.Context, pool *pgxpool.Pool, kek keys.KEK) ([]keys.RouterKey, error) {
	rows, err := pool.Query(ctx, `SELECT kid, secret_wrapped, not_before, not_after FROM router_keys WHERE not_after > now()`)
	if err != nil {
		return nil, err
	}
	type row struct {
		kid     string
		wrapped []byte
		nb, na  time.Time
	}
	raw, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (row, error) {
		var x row
		err := r.Scan(&x.kid, &x.wrapped, &x.nb, &x.na)
		return x, err
	})
	if err != nil {
		return nil, err
	}
	out := make([]keys.RouterKey, 0, len(raw))
	for _, x := range raw {
		secret, err := keys.UnwrapSecret(ctx, kek, x.wrapped, keys.RouterKeyAAD(x.kid))
		if err != nil {
			return nil, err
		}
		out = append(out, keys.RouterKey{KID: x.kid, Secret: secret, NotBefore: x.nb, NotAfter: x.na})
	}
	return out, nil
}
