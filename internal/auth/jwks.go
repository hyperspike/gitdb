package auth

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	jose "github.com/go-jose/go-jose/v4"
	"github.com/jonboulle/clockwork"
)

// KeySets caches issuers' JWKS (design §11.2): each set is refreshed every Refresh, and an
// unknown kid triggers a refetch at most once per MinRefetch. When an issuer is unreachable,
// the keys already fetched keep working (F30); only a key never seen fails.
//
// An issuer with a JWKS URL (0047) has its keys fetched from there, without discovery; one with
// a CA bundle has them fetched trusting only that bundle. The sets are kept per issuer, JWKS URL
// and bundle, so changing either fetches afresh.
type KeySets struct {
	Client     *http.Client
	Refresh    time.Duration // jwks_refresh
	MinRefetch time.Duration // an unknown kid refetches at most this often; 0 means 1m
	Clock      clockwork.Clock

	mu      sync.Mutex
	sets    map[keySource]*keySet
	clients map[string]*http.Client // by CA bundle
}

// keySource is where an issuer's keys come from.
type keySource struct{ issuer, jwksURL, caPEM string }

type keySet struct {
	mu        sync.Mutex
	keys      jose.JSONWebKeySet
	fetched   time.Time // last successful fetch
	attempted time.Time // last fetch attempt
}

// ErrUnknownKey is a kid the issuer's JWKS doesn't have, even after a refetch.
var ErrUnknownKey = errors.New("auth: unknown signing key")

func (k *KeySets) set(src keySource) *keySet {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.sets == nil {
		k.sets = map[keySource]*keySet{}
	}
	s, ok := k.sets[src]
	if !ok {
		s = &keySet{}
		k.sets[src] = s
	}
	return s
}

// client is the HTTP client for src: Client, or with a CA bundle a copy of it whose TLS trusts
// that bundle alone.
func (k *KeySets) client(src keySource) (*http.Client, error) {
	if src.caPEM == "" {
		return k.Client, nil
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	if c, ok := k.clients[src.caPEM]; ok {
		return c, nil
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM([]byte(src.caPEM)) {
		return nil, errors.New("the issuer's CA bundle has no certificates")
	}
	base := http.DefaultTransport
	c := &http.Client{}
	if k.Client != nil {
		*c = *k.Client
		if k.Client.Transport != nil {
			base = k.Client.Transport
		}
	}
	t, ok := base.(*http.Transport)
	if !ok {
		return nil, errors.New("an issuer with a CA bundle needs an *http.Transport")
	}
	t = t.Clone()
	t.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: pool}
	c.Transport = t
	if k.clients == nil {
		k.clients = map[string]*http.Client{}
	}
	k.clients[src.caPEM] = c
	return c, nil
}

// Key returns the issuer's verification key with this kid.
func (k *KeySets) Key(ctx context.Context, iss *OIDCIssuer, kid string) (*jose.JSONWebKey, error) {
	src := keySource{issuer: iss.Issuer, jwksURL: iss.JWKSURL, caPEM: iss.CAPEM}
	s := k.set(src)
	s.mu.Lock()
	defer s.mu.Unlock()
	now := k.Clock.Now()
	minRefetch := k.MinRefetch
	if minRefetch <= 0 {
		minRefetch = time.Minute
	}
	// Every fetch, scheduled or for an unknown kid, waits minRefetch after the last attempt,
	// so a dead or hostile issuer isn't fetched on every request.
	mayFetch := func() bool { return s.attempted.IsZero() || now.Sub(s.attempted) >= minRefetch }
	var fetchErr error
	if (s.fetched.IsZero() || now.Sub(s.fetched) >= k.Refresh) && mayFetch() {
		fetchErr = k.fetch(ctx, src, s, now)
	}
	if key := find(s.keys, kid); key != nil {
		return key, nil
	}
	if mayFetch() {
		fetchErr = k.fetch(ctx, src, s, now)
		if key := find(s.keys, kid); key != nil {
			return key, nil
		}
	}
	if fetchErr != nil {
		return nil, fmt.Errorf("auth: JWKS for %s: %w", iss.Issuer, fetchErr)
	}
	return nil, ErrUnknownKey
}

func find(set jose.JSONWebKeySet, kid string) *jose.JSONWebKey {
	for i := range set.Keys {
		if k := &set.Keys[i]; (kid == "" || k.KeyID == kid) && k.Use != "enc" {
			return k
		}
	}
	return nil
}

// fetch reads the issuer's discovery document, then its JWKS; or, with a JWKS URL, that alone.
// On failure the old keys stay.
func (k *KeySets) fetch(ctx context.Context, src keySource, s *keySet, now time.Time) error {
	s.attempted = now
	c, err := k.client(src)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	jwksURL := src.jwksURL
	if jwksURL == "" {
		var disc struct {
			Issuer  string `json:"issuer"`
			JWKSURI string `json:"jwks_uri"`
		}
		if err := getJSON(ctx, c, strings.TrimSuffix(src.issuer, "/")+"/.well-known/openid-configuration", &disc); err != nil {
			return err
		}
		if disc.Issuer != src.issuer || disc.JWKSURI == "" {
			return fmt.Errorf("discovery document names issuer %q, jwks_uri %q", disc.Issuer, disc.JWKSURI)
		}
		jwksURL = disc.JWKSURI
	}
	var set jose.JSONWebKeySet
	if err := getJSON(ctx, c, jwksURL, &set); err != nil {
		return err
	}
	s.keys, s.fetched = set, now
	return nil
}

func getJSON(ctx context.Context, c *http.Client, url string, v any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := c.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("GET %s: %s", url, resp.Status)
	}
	return json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(v)
}
