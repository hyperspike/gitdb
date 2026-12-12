package keys

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/jonboulle/clockwork"
)

// Session tokens (design §6 step 4, §10.3) are signed with router_keys: HMAC-SHA256 secrets
// the reconciler adds every session_key_rotation (M2.C5) and every router caches. A key
// signs from its not_before; it verifies until its not_after, which is one rotation period
// after the next key takes over, so a token signed just before a rotation stays valid (F29).

// RouterKey is one router_keys row with its secret unwrapped.
type RouterKey struct {
	KID       string
	Secret    []byte
	NotBefore time.Time
	NotAfter  time.Time
}

// NewRouterKey makes a key id and a 256-bit secret, and wraps the secret for router_keys.
func NewRouterKey(ctx context.Context, kek KEK) (kid string, wrapped []byte, err error) {
	var id [8]byte
	secret := make([]byte, 32)
	if _, err := rand.Read(id[:]); err != nil {
		return "", nil, err
	}
	if _, err := rand.Read(secret); err != nil {
		return "", nil, err
	}
	kid = hex.EncodeToString(id[:])
	wrapped, err = WrapSecret(ctx, kek, secret, RouterKeyAAD(kid))
	return kid, wrapped, err
}

// Claims are what a session token binds.
type Claims struct {
	Repo       int64     `json:"r"`
	Principal  int64     `json:"p"`
	Generation int64     `json:"g"`
	Expires    time.Time `json:"e"`
}

// Token errors.
var (
	ErrNoSigningKey = errors.New("keys: no router key is valid for signing")
	ErrBadToken     = errors.New("keys: malformed or forged session token")
	ErrExpiredToken = errors.New("keys: session token expired")
	ErrUnknownKey   = errors.New("keys: session token signed by an unknown or retired key")
)

// Ring is a router's cache of router_keys.
type Ring struct {
	clock clockwork.Clock
	mu    sync.RWMutex
	keys  map[string]RouterKey
}

// NewRing returns an empty ring.
func NewRing(clock clockwork.Clock) *Ring {
	if clock == nil {
		clock = clockwork.NewRealClock()
	}
	return &Ring{clock: clock, keys: map[string]RouterKey{}}
}

// Set replaces the ring's keys, as read from router_keys.
func (r *Ring) Set(keys []RouterKey) {
	m := make(map[string]RouterKey, len(keys))
	for _, k := range keys {
		m[k.KID] = k
	}
	r.mu.Lock()
	r.keys = m
	r.mu.Unlock()
}

// Len is the number of keys that still verify.
func (r *Ring) Len() int {
	now := r.clock.Now()
	r.mu.RLock()
	defer r.mu.RUnlock()
	n := 0
	for _, k := range r.keys {
		if now.Before(k.NotAfter) {
			n++
		}
	}
	return n
}

// signer is the newest key that has started.
func (r *Ring) signer() (RouterKey, bool) {
	now := r.clock.Now()
	r.mu.RLock()
	defer r.mu.RUnlock()
	var best RouterKey
	ok := false
	for _, k := range r.keys {
		if !now.Before(k.NotBefore) && now.Before(k.NotAfter) && (!ok || k.NotBefore.After(best.NotBefore)) {
			best, ok = k, true
		}
	}
	return best, ok
}

// Sign returns a token for c: base64url(claims) "." kid "." base64url(HMAC).
func (r *Ring) Sign(c Claims) (string, error) {
	k, ok := r.signer()
	if !ok {
		return "", ErrNoSigningKey
	}
	body, err := json.Marshal(c)
	if err != nil {
		return "", err
	}
	payload := base64.RawURLEncoding.EncodeToString(body) + "." + k.KID
	return payload + "." + base64.RawURLEncoding.EncodeToString(mac(k.Secret, payload)), nil
}

// Verify checks a token's signature, key and expiry and returns its claims.
func (r *Ring) Verify(tok string) (Claims, error) {
	var c Claims
	body, rest, ok1 := strings.Cut(tok, ".")
	kid, sig, ok2 := strings.Cut(rest, ".")
	if !ok1 || !ok2 {
		return c, ErrBadToken
	}
	now := r.clock.Now()
	r.mu.RLock()
	k, ok := r.keys[kid]
	r.mu.RUnlock()
	if !ok || !now.Before(k.NotAfter) {
		return c, fmt.Errorf("%w: %s", ErrUnknownKey, kid)
	}
	got, err := base64.RawURLEncoding.DecodeString(sig)
	if err != nil || !hmac.Equal(got, mac(k.Secret, body+"."+kid)) {
		return c, ErrBadToken
	}
	raw, err := base64.RawURLEncoding.DecodeString(body)
	if err != nil || json.Unmarshal(raw, &c) != nil {
		return c, ErrBadToken
	}
	if !now.Before(c.Expires) {
		return c, ErrExpiredToken
	}
	return c, nil
}

func mac(secret []byte, payload string) []byte {
	h := hmac.New(sha256.New, secret)
	h.Write([]byte(payload))
	return h.Sum(nil)
}
