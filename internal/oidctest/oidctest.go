// Package oidctest is a fake OIDC provider for tests: discovery, a JWKS with rotating keys,
// signed tokens, and the device authorization grant (RFC 8628) that gitdb login uses.
package oidctest

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	jose "github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
)

// Provider is a running fake IdP.
type Provider struct {
	t   testing.TB
	srv *httptest.Server

	mu      sync.Mutex
	keys    []jose.JSONWebKey // private; the first signs
	down    bool
	devices map[string]*device

	// JWKSFetches counts JWKS requests.
	JWKSFetches atomic.Int64
	// Now stamps tokens; nil uses time.Now. Tests with a fake clock set it.
	Now func() time.Time
}

type device struct {
	userCode string
	claims   map[string]any // set when the user approves
	denied   bool
}

// New starts a provider on a loopback port; it stops when the test ends.
func New(t testing.TB) *Provider {
	t.Helper()
	p := &Provider{t: t, devices: map[string]*device{}}
	p.Rotate()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /.well-known/openid-configuration", p.discovery)
	mux.HandleFunc("GET /jwks", p.jwks)
	mux.HandleFunc("POST /device", p.deviceAuth)
	mux.HandleFunc("POST /token", p.token)
	p.srv = httptest.NewServer(p.guard(mux))
	t.Cleanup(p.srv.Close)
	return p
}

// Issuer is the provider's issuer URL.
func (p *Provider) Issuer() string { return p.srv.URL }

// Addr is the provider's host:port.
func (p *Provider) Addr() string { return p.srv.Listener.Addr().(*net.TCPAddr).String() }

// JWKSHandler serves the provider's JWKS without its other endpoints, and isn't affected by
// SetDown: mounted on another server, it is an in-cluster address for the keys while the
// public issuer is unreachable.
func (p *Provider) JWKSHandler() http.Handler { return http.HandlerFunc(p.jwks) }

// SetDown makes every endpoint fail (F30) until called with false.
func (p *Provider) SetDown(down bool) {
	p.mu.Lock()
	p.down = down
	p.mu.Unlock()
}

// Rotate adds a new signing key; the old ones stay published.
func (p *Provider) Rotate() {
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		p.t.Fatal(err)
	}
	p.mu.Lock()
	p.keys = append([]jose.JSONWebKey{{Key: k, KeyID: fmt.Sprintf("k%d", len(p.keys)+1), Algorithm: string(jose.ES256), Use: "sig"}}, p.keys...)
	p.mu.Unlock()
}

// Unpublished returns a token signed by a key the JWKS doesn't list.
func (p *Provider) Unpublished(claims map[string]any) string {
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		p.t.Fatal(err)
	}
	return p.sign(jose.JSONWebKey{Key: k, KeyID: "rogue", Algorithm: string(jose.ES256)}, claims)
}

// Token signs claims with the current key. iss, iat and exp (10 minutes) are filled in
// unless claims sets them; a nil value removes a claim.
func (p *Provider) Token(claims map[string]any) string {
	p.mu.Lock()
	k := p.keys[0]
	p.mu.Unlock()
	return p.sign(k, claims)
}

func (p *Provider) sign(k jose.JSONWebKey, claims map[string]any) string {
	now := time.Now()
	if p.Now != nil {
		now = p.Now()
	}
	full := map[string]any{"iss": p.Issuer(), "iat": now.Unix(), "nbf": now.Unix(), "exp": now.Add(10 * time.Minute).Unix()}
	for name, v := range claims {
		if v == nil {
			delete(full, name)
			continue
		}
		full[name] = v
	}
	s, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.SignatureAlgorithm(k.Algorithm), Key: k},
		(&jose.SignerOptions{}).WithType("JWT").WithHeader("kid", k.KeyID))
	if err != nil {
		p.t.Fatal(err)
	}
	tok, err := jwt.Signed(s).Claims(full).Serialize()
	if err != nil {
		p.t.Fatal(err)
	}
	return tok
}

func (p *Provider) guard(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p.mu.Lock()
		down := p.down
		p.mu.Unlock()
		if down {
			http.Error(w, "down", http.StatusServiceUnavailable)
			return
		}
		h.ServeHTTP(w, r)
	})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func (p *Provider) discovery(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"issuer":                        p.Issuer(),
		"jwks_uri":                      p.Issuer() + "/jwks",
		"device_authorization_endpoint": p.Issuer() + "/device",
		"token_endpoint":                p.Issuer() + "/token",
		"grant_types_supported":         []string{"urn:ietf:params:oauth:grant-type:device_code"},
	})
}

func (p *Provider) jwks(w http.ResponseWriter, _ *http.Request) {
	p.JWKSFetches.Add(1)
	p.mu.Lock()
	var set jose.JSONWebKeySet
	for _, k := range p.keys {
		set.Keys = append(set.Keys, k.Public())
	}
	p.mu.Unlock()
	writeJSON(w, http.StatusOK, set)
}

// deviceAuth starts a device authorization (RFC 8628 §3.1).
func (p *Provider) deviceAuth(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil || r.Form.Get("client_id") == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_client"})
		return
	}
	p.mu.Lock()
	n := len(p.devices) + 1
	code, user := fmt.Sprintf("dev-%d", n), fmt.Sprintf("USER-%04d", n)
	p.devices[code] = &device{userCode: user}
	p.mu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{
		"device_code": code, "user_code": user, "verification_uri": p.Issuer() + "/activate",
		"verification_uri_complete": p.Issuer() + "/activate?user_code=" + user, "expires_in": 600, "interval": 1,
	})
}

// Approve completes the pending device authorization with userCode as a user with these ID
// token claims (sub at least).
func (p *Provider) Approve(userCode string, claims map[string]any) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, d := range p.devices {
		if d.userCode == userCode {
			d.claims = claims
			return
		}
	}
	p.t.Fatalf("oidctest: no device authorization %s", userCode)
}

// Deny refuses the pending device authorization with userCode.
func (p *Provider) Deny(userCode string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, d := range p.devices {
		if d.userCode == userCode {
			d.denied = true
		}
	}
}

// token is the token endpoint for the device_code grant (RFC 8628 §3.4).
func (p *Provider) token(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil || r.Form.Get("grant_type") != "urn:ietf:params:oauth:grant-type:device_code" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "unsupported_grant_type"})
		return
	}
	p.mu.Lock()
	d, ok := p.devices[r.Form.Get("device_code")]
	var claims map[string]any
	denied := false
	if ok {
		claims, denied = d.claims, d.denied
	}
	p.mu.Unlock()
	switch {
	case !ok:
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_grant"})
	case denied:
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "access_denied"})
	case claims == nil:
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "authorization_pending"})
	default:
		c := map[string]any{"aud": r.Form.Get("client_id")}
		for k, v := range claims {
			c[k] = v
		}
		writeJSON(w, http.StatusOK, map[string]any{"access_token": "opaque", "token_type": "Bearer",
			"id_token": p.Token(c), "expires_in": 600})
	}
}
