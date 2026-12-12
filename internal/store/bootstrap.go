package store

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/hyperspike/gitdb/internal/auth"
)

// ErrBootstrapped means a site admin already exists, so bootstrap refuses to make another.
var ErrBootstrapped = errors.New("store: a site admin already exists; create more through the admin API")

// Bootstrap creates the first site admin and a token for them (design §11.4). It runs as the
// migrator (BYPASSRLS), straight against PostgreSQL, so a fresh cluster never has a default
// password. The token is returned once and stored only as its hash.
func Bootstrap(ctx context.Context, dsn, name string, ttl time.Duration) (string, error) {
	pool, err := Open(ctx, dsn)
	if err != nil {
		return "", err
	}
	defer pool.Close()
	tok, lookup, err := auth.NewToken(auth.Personal)
	if err != nil {
		return "", err
	}
	err = pgx.BeginTxFunc(ctx, pool, pgx.TxOptions{IsoLevel: pgx.Serializable}, func(tx pgx.Tx) error {
		// The migrator writes as the schema owner, as the migrations do.
		if _, err := tx.Exec(ctx, "SET LOCAL ROLE gitdb_owner"); err != nil {
			return err
		}
		var exists bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM principals WHERE is_site_admin AND disabled_at IS NULL)`).Scan(&exists); err != nil {
			return err
		}
		if exists {
			return ErrBootstrapped
		}
		var pid, cid int64
		if err := tx.QueryRow(ctx, `INSERT INTO principals (kind, name, is_site_admin) VALUES ('user', $1, true) RETURNING id`, name).Scan(&pid); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `INSERT INTO credentials (principal_id, kind, lookup, expires_at, description)
			VALUES ($1, 'token', $2, $3, 'bootstrap') RETURNING id`, pid, lookup, time.Now().Add(ttl)).Scan(&cid); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `INSERT INTO audit_log (org_id, actor_id, credential_id, action, target)
			VALUES (NULL, NULL, NULL, 'bootstrap', jsonb_build_object('principal', $1::bigint, 'credential', $2::bigint))`, pid, cid)
		return err
	})
	if err != nil {
		return "", err
	}
	return tok, nil
}
