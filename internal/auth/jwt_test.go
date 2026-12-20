package auth_test

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/jonboulle/clockwork"

	"github.com/hyperspike/gitdb/internal/auth"
	"github.com/hyperspike/gitdb/internal/oidctest"
)

type fedStore struct {
	auth.Store
	iss   auth.OIDCIssuer
	pols  []auth.TrustPolicy
	users map[string]int64 // subject → user, for a user-token issuer
}

func (s *fedStore) IssuerTokenUser(_ context.Context, _ int64, sub, _ string) (int64, bool, error) {
	id, ok := s.users[sub]
	return id, ok, nil
}

func (s *fedStore) LookupOIDCIssuer(_ context.Context, iss string) (auth.OIDCIssuer, bool, error) {
	return s.iss, iss == s.iss.Issuer, nil
}

func (s *fedStore) TrustPolicies(context.Context, int64) ([]auth.TrustPolicy, error) {
	return s.pols, nil
}

func fedAuth(idp *oidctest.Provider, pols ...auth.TrustPolicy) (*auth.Authenticator, *clockwork.FakeClock) {
	clock := clockwork.NewFakeClockAt(time.Now())
	s := &fedStore{iss: auth.OIDCIssuer{ID: 1, Issuer: idp.Issuer(), Audience: "gitdb"}, pols: pols}
	a := auth.NewAuthenticator(s, 30*time.Second, clock)
	a.SetFederation(&auth.Federation{Store: s, ClockSkew: time.Minute, MaxTTL: time.Hour,
		Keys: &auth.KeySets{Client: http.DefaultClient, Refresh: 15 * time.Minute, Clock: clock}})
	return a, clock
}

// M3.O2: the checks of design §11.2, and trust-policy matching.
func TestFederatedJWT(t *testing.T) {
	idp := oidctest.New(t)
	ci := auth.TrustPolicy{ID: 1, Principal: 50, Claims: map[string]string{"repository": "acme/api", "ref": "refs/heads/*"},
		Scope: auth.Scope{MaxRole: "write"}}
	a, clock := fedAuth(idp, ci, auth.TrustPolicy{ID: 2, Principal: 60, Claims: map[string]string{"repository": "acme/other"}})
	idp.Now = clock.Now
	ctx := context.Background()
	good := map[string]any{"aud": "gitdb", "repository": "acme/api", "ref": "refs/heads/main", "sub": "repo:acme/api"}
	with := func(k string, v any) map[string]any {
		c := map[string]any{}
		for x, y := range good {
			c[x] = y
		}
		c[k] = v
		return c
	}

	p, err := a.Authenticate(ctx, idp.Token(good))
	if err != nil || p.ID != 50 || p.Kind != "service" || p.Method != "federated" || p.Scope.MaxRole != "write" || p.ExpiresAt.IsZero() {
		t.Fatalf("good token: %+v %v", p, err)
	}
	if !auth.LooksLikeJWT(idp.Token(good)) || auth.LooksLikeJWT("gdb_pat_a.b.c") {
		t.Fatal("LooksLikeJWT")
	}
	now := time.Now()
	for name, raw := range map[string]string{
		"wrong audience":   idp.Token(with("aud", "other")),
		"audience list":    idp.Token(with("aud", []string{"x", "y"})),
		"expired":          idp.Token(with("exp", now.Add(-2*time.Minute).Unix())),
		"not yet valid":    idp.Token(with("nbf", now.Add(5*time.Minute).Unix())),
		"issued in future": idp.Token(with("iat", now.Add(5*time.Minute).Unix())),
		"too long":         idp.Token(with("exp", now.Add(2*time.Hour).Unix())),
		"no exp":           idp.Token(with("exp", nil)),
		"no iat":           idp.Token(with("iat", nil)),
		"other issuer":     idp.Token(with("iss", "https://evil.example")),
		"unknown key":      idp.Unpublished(good),
		"no policy":        idp.Token(with("repository", "acme/nope")),
		"policy glob miss": idp.Token(with("ref", "refs/tags/v1")),
		"tampered":         idp.Token(good)[:20] + "x" + idp.Token(good)[21:],
	} {
		if _, err := a.Authenticate(ctx, raw); !errors.Is(err, auth.ErrUnauthenticated) {
			t.Errorf("%s: err = %v", name, err)
		}
	}
	// A list claim matches when any element does; the audience list containing ours passes.
	if p, err := a.Authenticate(ctx, idp.Token(with("aud", []string{"x", "gitdb"}))); err != nil || p.ID != 50 {
		t.Errorf("aud list containing gitdb: %v", err)
	}

	// Ambiguous: two service accounts match.
	b, _ := fedAuth(idp, ci, auth.TrustPolicy{ID: 3, Principal: 70, Claims: map[string]string{"repository": "acme/*"}})
	if _, err := b.Authenticate(ctx, idp.Token(good)); !errors.Is(err, auth.ErrUnauthenticated) {
		t.Errorf("ambiguous: %v", err)
	}
	// Two policies for the same account are not ambiguous.
	c, _ := fedAuth(idp, ci, auth.TrustPolicy{ID: 3, Principal: 50, Claims: map[string]string{"sub": "repo:acme/*"}})
	if _, err := c.Authenticate(ctx, idp.Token(good)); err != nil {
		t.Errorf("same account twice: %v", err)
	}

	// JWKS: a rotated key is fetched on first sight, at most once a minute; when the IdP is
	// down, known keys keep working and only new keys fail (F30).
	fetches := idp.JWKSFetches.Load()
	idp.Rotate()
	if _, err := a.Authenticate(ctx, idp.Token(with("jti", "0"))); !errors.Is(err, auth.ErrUnauthenticated) {
		t.Fatalf("a new key within a minute of the last fetch: %v", err)
	}
	clock.Advance(time.Minute)
	if _, err := a.Authenticate(ctx, idp.Token(with("jti", "1"))); err != nil {
		t.Fatalf("rotated key: %v", err)
	}
	if idp.JWKSFetches.Load() != fetches+1 {
		t.Fatalf("JWKS fetched %d times for one rotation", idp.JWKSFetches.Load()-fetches)
	}
	for range 3 {
		_, _ = a.Authenticate(ctx, idp.Unpublished(with("jti", "2")))
	}
	if idp.JWKSFetches.Load() != fetches+1 {
		t.Fatal("unknown kids refetched within the minute")
	}
	idp.SetDown(true)
	clock.Advance(20 * time.Minute) // past jwks_refresh: due, and the fetch fails
	if _, err := a.Authenticate(ctx, idp.Token(with("jti", "3"))); err != nil {
		t.Fatalf("known key with the IdP down: %v", err)
	}
	idp.Rotate()
	clock.Advance(2 * time.Minute)
	if _, err := a.Authenticate(ctx, idp.Token(with("jti", "4"))); !errors.Is(err, auth.ErrIssuerUnavailable) {
		t.Fatalf("new key with the IdP down: err = %v, want a fetch error", err)
	}
	idp.SetDown(false)
	clock.Advance(2 * time.Minute)
	if _, err := a.Authenticate(ctx, idp.Token(with("jti", "5"))); err != nil {
		t.Fatalf("after the IdP is back: %v", err)
	}
}

func TestCapScope(t *testing.T) {
	p := &auth.Principal{ID: 1, Scope: auth.Scope{Repos: []int64{5}, MaxRole: "read"}}
	if p.CapScope(5, auth.Admin) != auth.Read || p.CapScope(6, auth.Admin) != auth.NoAccess {
		t.Fatal("scope not applied to a principal without a credential")
	}
	p.CredentialID = 9 // PostgreSQL applied it already
	if p.CapScope(6, auth.Admin) != auth.Admin {
		t.Fatal("scope applied twice")
	}
}

// M5.A2: a user-token issuer's token authenticates the user its subject is linked to, narrowed
// by its gitdb_scope claim. A subject linked to no one, a bad scope claim, or a token that is
// both a user and a service account is refused; another issuer's linked subjects mean nothing.
func TestUserTokens(t *testing.T) {
	idp := oidctest.New(t)
	agent := auth.TrustPolicy{ID: 1, Principal: 50, Claims: map[string]string{"sub": "spiffe://forge/agent/*"}}
	a, clock := fedAuth(idp, agent)
	idp.Now = clock.Now
	ctx := context.Background()
	tok := func(c map[string]any) string { c["aud"] = "gitdb"; return idp.Token(c) }

	// Not a user-token issuer: the linked subject is ignored, so only policies count.
	if _, err := a.Authenticate(ctx, tok(map[string]any{"sub": "u-alice"})); !errors.Is(err, auth.ErrUnauthenticated) {
		t.Fatalf("user token from an ordinary issuer: %v", err)
	}

	s := &fedStore{iss: auth.OIDCIssuer{ID: 1, Issuer: idp.Issuer(), Audience: "gitdb", UserTokens: true},
		pols: []auth.TrustPolicy{agent}, users: map[string]int64{"u-alice": 7, "spiffe://forge/agent/x": 8}}
	a = auth.NewAuthenticator(s, 30*time.Second, clock)
	a.SetFederation(&auth.Federation{Store: s, ClockSkew: time.Minute, MaxTTL: time.Hour,
		Keys: &auth.KeySets{Client: http.DefaultClient, Refresh: 15 * time.Minute, Clock: clock}})

	p, err := a.Authenticate(ctx, tok(map[string]any{"sub": "u-alice"}))
	if err != nil || p.ID != 7 || p.Kind != "user" || p.Method != "issuer_token" || p.CredentialID != 0 || p.ExpiresAt.IsZero() {
		t.Fatalf("user token: %+v %v", p, err)
	}
	if p.CapScope(3, auth.Admin) != auth.Admin {
		t.Fatal("a token without a scope claim was narrowed")
	}
	p, err = a.Authenticate(ctx, tok(map[string]any{"sub": "u-alice",
		auth.ScopeClaim: map[string]any{"repos": []int64{3}, "max_role": "read", "ref_patterns": []string{"refs/heads/a/*"}}}))
	if err != nil || p.CapScope(3, auth.Admin) != auth.Read || p.CapScope(4, auth.Admin) != auth.NoAccess ||
		len(p.Scope.RefPatterns) != 1 {
		t.Fatalf("scoped user token: %+v %v", p, err)
	}
	// Workloads still go through policies.
	if p, err := a.Authenticate(ctx, tok(map[string]any{"sub": "spiffe://forge/agent/y"})); err != nil || p.ID != 50 || p.Method != "federated" {
		t.Fatalf("SPIFFE agent through its policy: %+v %v", p, err)
	}
	for name, c := range map[string]map[string]any{
		"unlinked subject":   {"sub": "u-nobody"},
		"no subject":         {"jti": "x"},
		"unknown scope key":  {"sub": "u-alice", auth.ScopeClaim: map[string]any{"role": "admin"}},
		"bad max_role":       {"sub": "u-alice", auth.ScopeClaim: map[string]any{"max_role": "owner"}},
		"scope not a object": {"sub": "u-alice", auth.ScopeClaim: "read"},
		"user and service":   {"sub": "spiffe://forge/agent/x"},
	} {
		if _, err := a.Authenticate(ctx, tok(c)); !errors.Is(err, auth.ErrUnauthenticated) {
			t.Errorf("%s: err = %v", name, err)
		}
	}
}
