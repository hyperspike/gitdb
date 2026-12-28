package store

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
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
	p.Method = credKind
	if err := json.Unmarshal(scope, &p.Scope); err != nil {
		return auth.Principal{}, false, err
	}
	if expires != nil {
		p.ExpiresAt = *expires
	}
	return p, true, nil
}

// LookupSSHCA implements auth.Store.
func (s AuthStore) LookupSSHCA(ctx context.Context, fingerprint string) (auth.SSHCA, bool, error) {
	var (
		ca      auth.SSHCA
		pattern *string
		org     *int64
	)
	err := s.Pool.QueryRow(ctx, `SELECT issuer_id, ca_public_key, principal_pattern, owner_org_id
		FROM gitdb.lookup_ssh_ca($1)`, fingerprint).Scan(&ca.IssuerID, &ca.Key, &pattern, &org)
	if errors.Is(err, pgx.ErrNoRows) {
		return auth.SSHCA{}, false, nil
	}
	if err != nil {
		return auth.SSHCA{}, false, err
	}
	if pattern != nil {
		ca.PrincipalPattern = *pattern
	}
	if org != nil {
		ca.OrgID = *org
	}
	return ca, true, nil
}

// LookupCertUser implements auth.Store.
func (s AuthStore) LookupCertUser(ctx context.Context, issuer int64, name, keyID string, serial int64) (int64, bool, bool, error) {
	var (
		id      int64
		revoked bool
	)
	err := s.Pool.QueryRow(ctx, `SELECT principal_id, revoked FROM gitdb.lookup_ssh_cert_user($1, $2, $3, $4)`,
		issuer, name, keyID, serial).Scan(&id, &revoked)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, false, false, nil
	}
	if err != nil {
		return 0, false, false, err
	}
	return id, revoked, true, nil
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

var _ auth.FederationStore = AuthStore{}

// LookupOIDCIssuer implements auth.FederationStore.
func (s AuthStore) LookupOIDCIssuer(ctx context.Context, issuer string) (auth.OIDCIssuer, bool, error) {
	iss := auth.OIDCIssuer{Issuer: issuer}
	var org *int64
	err := s.Pool.QueryRow(ctx, `SELECT issuer_id, audience, owner_org_id, login, auto_provision, user_tokens,
		coalesce(jwks_url, ''), coalesce(ca_pem, '') FROM gitdb.lookup_oidc_issuer($1)`, issuer).
		Scan(&iss.ID, &iss.Audience, &org, &iss.Login, &iss.AutoProvision, &iss.UserTokens, &iss.JWKSURL, &iss.CAPEM)
	if errors.Is(err, pgx.ErrNoRows) {
		return auth.OIDCIssuer{}, false, nil
	}
	if err != nil {
		return auth.OIDCIssuer{}, false, err
	}
	if org != nil {
		iss.OrgID = *org
	}
	return iss, true, nil
}

// IssuerTokenUser implements auth.FederationStore. A subject that would auto-provision under
// an invalid or taken login names no one, so the token is refused like an unlinked one.
func (s AuthStore) IssuerTokenUser(ctx context.Context, issuer int64, subject, username string) (int64, bool, error) {
	var id int64
	err := s.Pool.QueryRow(ctx, `SELECT principal_id FROM gitdb.issuer_token_user($1, $2, $3)`, issuer, subject, username).Scan(&id)
	var pe *pgconn.PgError
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return 0, false, nil
	case errors.As(err, &pe) && (pe.Code == "22023" || pe.Code == "23505"): // invalid_parameter_value, unique_violation
		return 0, false, nil
	case err != nil:
		return 0, false, err
	}
	return id, true, nil
}

// PrincipalName is the login of principal id, for an AuthzProvider's CheckRequest.
func (s AuthStore) PrincipalName(ctx context.Context, id int64) (string, error) {
	var name string
	err := s.Pool.QueryRow(ctx, `SELECT coalesce(gitdb.principal_name($1), '')`, id).Scan(&name)
	return name, err
}

// TrustPolicies implements auth.FederationStore.
func (s AuthStore) TrustPolicies(ctx context.Context, issuer int64) ([]auth.TrustPolicy, error) {
	rows, err := s.Pool.Query(ctx, `SELECT policy_id, claims, principal_id, scope FROM gitdb.lookup_trust_policies($1)`, issuer)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (auth.TrustPolicy, error) {
		var (
			p             auth.TrustPolicy
			claims, scope []byte
		)
		if err := r.Scan(&p.ID, &claims, &p.Principal, &scope); err != nil {
			return p, err
		}
		if err := json.Unmarshal(claims, &p.Claims); err != nil {
			return p, err
		}
		return p, json.Unmarshal(scope, &p.Scope)
	})
}
