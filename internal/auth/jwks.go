package auth

import (
	"context"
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
type KeySets struct {
	Client     *http.Client
	Refresh    time.Duration // jwks_refresh
	MinRefetch time.Duration // an unknown kid refetches at most this often; 0 means 1m
	Clock      clockwork.Clock

	mu   sync.Mutex
	sets map[string]*keySet
}

type keySet struct {
	mu        sync.Mutex
	keys      jose.JSONWebKeySet
	fetched   time.Time // last successful fetch
	attempted time.Time // last fetch attempt
}

// ErrUnknownKey is a kid the issuer's JWKS doesn't have, even after a refetch.
var ErrUnknownKey = errors.New("auth: unknown signing key")

func (k *KeySets) set(issuer string) *keySet {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.sets == nil {
		k.sets = map[string]*keySet{}
	}
	s, ok := k.sets[issuer]
	if !ok {
		s = &keySet{}
		k.sets[issuer] = s
	}
	return s
}

// Key returns the issuer's verification key with this kid.
func (k *KeySets) Key(ctx context.Context, issuer, kid string) (*jose.JSONWebKey, error) {
	s := k.set(issuer)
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
		fetchErr = k.fetch(ctx, issuer, s, now)
	}
	if key := find(s.keys, kid); key != nil {
		return key, nil
	}
	if mayFetch() {
		fetchErr = k.fetch(ctx, issuer, s, now)
		if key := find(s.keys, kid); key != nil {
			return key, nil
		}
	}
	if fetchErr != nil {
		return nil, fmt.Errorf("auth: JWKS for %s: %w", issuer, fetchErr)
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

// fetch reads the issuer's discovery document, then its JWKS. On failure the old keys stay.
func (k *KeySets) fetch(ctx context.Context, issuer string, s *keySet, now time.Time) error {
	s.attempted = now
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	var disc struct {
		Issuer  string `json:"issuer"`
		JWKSURI string `json:"jwks_uri"`
	}
	if err := k.getJSON(ctx, strings.TrimSuffix(issuer, "/")+"/.well-known/openid-configuration", &disc); err != nil {
		return err
	}
	if disc.Issuer != issuer || disc.JWKSURI == "" {
		return fmt.Errorf("discovery document names issuer %q, jwks_uri %q", disc.Issuer, disc.JWKSURI)
	}
	var set jose.JSONWebKeySet
	if err := k.getJSON(ctx, disc.JWKSURI, &set); err != nil {
		return err
	}
	s.keys, s.fetched = set, now
	return nil
}

func (k *KeySets) getJSON(ctx context.Context, url string, v any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := k.Client.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("GET %s: %s", url, resp.Status)
	}
	return json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(v)
}
