package store

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/hyperspike/gitdb/internal/auth"
)

// AuthStore is auth.Store over PostgreSQL, run as gitdb_router.
type AuthStore struct{ Pool *pgxpool.Pool }

var _ auth.Store = AuthStore{}

// LookupCredential implements auth.Store.
func (s AuthStore) LookupCredential(ctx context.Context, lookup []byte) (auth.Principal, bool, error) {
	var (
		p        auth.Principal
		credKind string
		scope    []byte
		expires  *time.Time
	)
	err := s.Pool.QueryRow(ctx, `SELECT credential_id, principal_id, principal_kind, kind, scope, expires_at
		FROM gitdb.lookup_credential($1)`, lookup).Scan(&p.CredentialID, &p.ID, &p.Kind, &credKind, &scope, &expires)
	if errors.Is(err, pgx.ErrNoRows) {
		return auth.Principal{}, false, nil
	}
	if err != nil {
		return auth.Principal{}, false, err
	}
	if credKind != "token" {
		return auth.Principal{}, false, nil
	}
	if err := json.Unmarshal(scope, &p.Scope); err != nil {
		return auth.Principal{}, false, err
	}
	if expires != nil {
		p.ExpiresAt = *expires
	}
	return p, true, nil
}

// TouchCredential implements auth.Store.
func (s AuthStore) TouchCredential(ctx context.Context, id int64) error {
	_, err := s.Pool.Exec(ctx, `SELECT gitdb.touch_credential($1)`, id)
	return err
}

// EffectiveRole implements auth.Store.
func (s AuthStore) EffectiveRole(ctx context.Context, org, repo int64, p *auth.Principal) (auth.Role, error) {
	var role *string
	var cred *int64
	if p.CredentialID != 0 {
		cred = &p.CredentialID
	}
	err := SecureTx(ctx, s.Pool, org, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT gitdb_effective_role($1, $2, $3)`, p.ID, cred, repo).Scan(&role)
	})
	if err != nil || role == nil {
		return auth.NoAccess, err
	}
	return auth.ParseRole(*role), nil
}
