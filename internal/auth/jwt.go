package auth

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	jose "github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
)

// OIDCIssuer is a trusted OIDC issuer (trusted_issuers, kind 'oidc').
type OIDCIssuer struct {
	ID       int64
	Issuer   string
	Audience string
	// OrgID owns the issuer, or 0 for a site-wide one. An org's issuer may only map to that
	// org's service accounts.
	OrgID         int64
	Login         bool // used by gitdb login
	AutoProvision bool // gitdb login may create users on first login
}

// TrustPolicy maps a federated workload identity to a service account (design §11.2).
type TrustPolicy struct {
	ID        int64
	Claims    map[string]string // claim → exact value or glob; all must match
	Principal int64
	Scope     Scope
}

// FederationStore is what JWT checks read from PostgreSQL.
type FederationStore interface {
	// LookupOIDCIssuer returns the enabled OIDC issuer with this iss, or ok=false.
	LookupOIDCIssuer(ctx context.Context, issuer string) (iss OIDCIssuer, ok bool, err error)
	// TrustPolicies returns the issuer's enabled policies whose service account is active.
	TrustPolicies(ctx context.Context, issuerID int64) ([]TrustPolicy, error)
}

// Federation configures JWT checks.
type Federation struct {
	Store     FederationStore
	Keys      *KeySets
	ClockSkew time.Duration // clock_skew
	MaxTTL    time.Duration // federated_token_max_ttl
}

// SetFederation turns on federated JWTs; without it a JWT is an unknown credential.
func (a *Authenticator) SetFederation(f *Federation) { a.fed = f }

// jwtAlgs are the signature algorithms accepted; "none" and HMAC never are.
var jwtAlgs = []jose.SignatureAlgorithm{jose.RS256, jose.RS384, jose.RS512, jose.PS256, jose.PS384, jose.PS512,
	jose.ES256, jose.ES384, jose.ES512, jose.EdDSA}

// ErrIssuerUnavailable means a JWT is signed by a key the router hasn't fetched yet and the
// issuer's JWKS can't be reached (F30). The HTTP answer is 503.
var ErrIssuerUnavailable = errors.New("auth: token issuer unreachable")

// LooksLikeJWT tells a JWT (three dot-separated parts) from a GitDB token (gdb_ prefix).
func LooksLikeJWT(s string) bool {
	return strings.Count(s, ".") == 2 && !strings.HasPrefix(s, "gdb_")
}

// Claims are a verified JWT's claims.
type Claims map[string]any

// VerifyJWT checks a JWT from a trusted issuer (design §11.2): signature against the issuer's
// JWKS, iss, aud, exp/nbf/iat within clock_skew, and a lifetime within federated_token_max_ttl.
// It returns the issuer and every claim. Any failure is ErrUnauthenticated, except an issuer
// whose JWKS can't be fetched, which is an error so the caller can tell it apart (F30).
func (a *Authenticator) VerifyJWT(ctx context.Context, raw string) (*OIDCIssuer, Claims, error) {
	if a.fed == nil {
		return nil, nil, ErrUnauthenticated
	}
	tok, err := jwt.ParseSigned(raw, jwtAlgs)
	if err != nil || len(tok.Headers) != 1 {
		return nil, nil, ErrUnauthenticated
	}
	var unverified jwt.Claims
	if err := tok.UnsafeClaimsWithoutVerification(&unverified); err != nil || unverified.Issuer == "" {
		return nil, nil, ErrUnauthenticated
	}
	iss, err := a.oidcIssuer(ctx, unverified.Issuer)
	if err != nil {
		return nil, nil, err
	}
	if iss == nil {
		return nil, nil, ErrUnauthenticated
	}
	key, err := a.fed.Keys.Key(ctx, iss.Issuer, tok.Headers[0].KeyID)
	if errors.Is(err, ErrUnknownKey) {
		return nil, nil, ErrUnauthenticated
	}
	if err != nil {
		return nil, nil, fmt.Errorf("%w: %v", ErrIssuerUnavailable, err)
	}
	var std jwt.Claims
	claims := Claims{}
	if err := tok.Claims(key.Key, &std, &claims); err != nil {
		return nil, nil, ErrUnauthenticated
	}
	now := a.clock.Now()
	if err := std.ValidateWithLeeway(jwt.Expected{Issuer: iss.Issuer, AnyAudience: jwt.Audience{iss.Audience}, Time: now}, a.fed.ClockSkew); err != nil {
		return nil, nil, ErrUnauthenticated
	}
	if std.Expiry == nil || std.IssuedAt == nil || std.Expiry.Time().Sub(std.IssuedAt.Time()) > a.fed.MaxTTL {
		return nil, nil, ErrUnauthenticated
	}
	if std.IssuedAt.Time().After(now.Add(a.fed.ClockSkew)) {
		return nil, nil, ErrUnauthenticated
	}
	return iss, claims, nil
}

// authenticateJWT maps a federated JWT to a service account through the issuer's trust
// policies. Exactly one service account must match; several is ambiguous and refused.
func (a *Authenticator) authenticateJWT(ctx context.Context, raw string) (*Principal, error) {
	sum := sha256.Sum256([]byte(raw))
	key := "jwt:" + hex.EncodeToString(sum[:])
	now := a.clock.Now()
	a.mu.Lock()
	e, hit := a.cache[key]
	a.mu.Unlock()
	if hit && now.Before(e.exp) {
		return a.use(ctx, e, now)
	}
	iss, claims, err := a.VerifyJWT(ctx, raw)
	if err != nil {
		if errors.Is(err, ErrUnauthenticated) {
			a.store1(key, authEntry{exp: now.Add(a.ttl)}, now)
		}
		return nil, err
	}
	pols, err := a.trustPolicies(ctx, iss.ID)
	if err != nil {
		return nil, err
	}
	var match *TrustPolicy
	for i := range pols {
		if !pols[i].Matches(claims) {
			continue
		}
		if match != nil && match.Principal != pols[i].Principal {
			return nil, ErrUnauthenticated // ambiguous
		}
		if match == nil {
			match = &pols[i]
		}
	}
	exp := claims.expiry()
	e = authEntry{exp: minTime(now.Add(a.ttl), exp)}
	if match != nil {
		e.p = &Principal{ID: match.Principal, Kind: "service", Method: "federated", Scope: match.Scope, ExpiresAt: exp}
	}
	a.store1(key, e, now)
	return a.use(ctx, e, now)
}

func minTime(a, b time.Time) time.Time {
	if b.Before(a) {
		return b
	}
	return a
}

func (c Claims) expiry() time.Time {
	if f, ok := c["exp"].(float64); ok {
		return time.Unix(int64(f), 0)
	}
	return time.Time{}
}

// Matches reports whether every matcher matches its claim. A claim that is a list matches
// when any element does; numbers and booleans compare as their JSON text.
func (p *TrustPolicy) Matches(c Claims) bool {
	if len(p.Claims) == 0 {
		return false // a policy matching every token of an issuer is never what was meant
	}
	for name, want := range p.Claims {
		if !claimMatches(c[name], want) {
			return false
		}
	}
	return true
}

func claimMatches(v any, want string) bool {
	switch x := v.(type) {
	case string:
		return x == want || strings.ContainsAny(want, "*?[") && MatchRef(want, x)
	case []any:
		for _, e := range x {
			if claimMatches(e, want) {
				return true
			}
		}
		return false
	case bool, float64:
		return fmt.Sprint(x) == want
	}
	return false
}

// oidcIssuer looks up an issuer, caching hits and misses for the TTL.
func (a *Authenticator) oidcIssuer(ctx context.Context, iss string) (*OIDCIssuer, error) {
	now := a.clock.Now()
	a.mu.Lock()
	e, hit := a.issuers[iss]
	a.mu.Unlock()
	if hit && now.Before(e.exp) {
		return e.iss, nil
	}
	got, ok, err := a.fed.Store.LookupOIDCIssuer(ctx, iss)
	if err != nil {
		return nil, err
	}
	e = issuerEntry{exp: now.Add(a.ttl)}
	if ok {
		e.iss = &got
	}
	a.mu.Lock()
	if len(a.issuers) >= 1000 {
		clear(a.issuers)
	}
	a.issuers[iss] = e
	a.mu.Unlock()
	return e.iss, nil
}

type issuerEntry struct {
	iss *OIDCIssuer
	exp time.Time
}

type policyEntry struct {
	pols []TrustPolicy
	exp  time.Time
}

func (a *Authenticator) trustPolicies(ctx context.Context, issuer int64) ([]TrustPolicy, error) {
	now := a.clock.Now()
	a.mu.Lock()
	e, hit := a.policies[issuer]
	a.mu.Unlock()
	if hit && now.Before(e.exp) {
		return e.pols, nil
	}
	pols, err := a.fed.Store.TrustPolicies(ctx, issuer)
	if err != nil {
		return nil, err
	}
	sort.Slice(pols, func(i, j int) bool { return pols[i].ID < pols[j].ID })
	a.mu.Lock()
	a.policies[issuer] = policyEntry{pols: pols, exp: now.Add(a.ttl)}
	a.mu.Unlock()
	return pols, nil
}
