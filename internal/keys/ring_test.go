package keys

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/jonboulle/clockwork"
)

func TestRingRotation(t *testing.T) {
	clock := clockwork.NewFakeClock()
	t0 := clock.Now()
	day := 24 * time.Hour
	k1 := RouterKey{KID: "k1", Secret: []byte("one"), NotBefore: t0, NotAfter: t0.Add(2 * day)}
	k2 := RouterKey{KID: "k2", Secret: []byte("two"), NotBefore: t0.Add(day), NotAfter: t0.Add(3 * day)}
	r := NewRing(clock)
	if _, err := r.Sign(Claims{}); !errors.Is(err, ErrNoSigningKey) {
		t.Fatalf("empty ring signed: %v", err)
	}
	r.Set([]RouterKey{k1, k2}) // k2 published ahead of its start
	claims := Claims{Repo: 7, Principal: 3, Generation: 42, Expires: t0.Add(day + 10*time.Minute)}

	// Before k2 starts, k1 signs.
	clock.Advance(day - time.Minute)
	tok, err := r.Sign(claims)
	if err != nil || !strings.Contains(tok, ".k1.") {
		t.Fatalf("sign before rotation: %q %v", tok, err)
	}
	// F29: the rotation happens mid-fetch; the token from k1 still verifies.
	clock.Advance(2 * time.Minute)
	if tok2, _ := r.Sign(claims); !strings.Contains(tok2, ".k2.") {
		t.Fatalf("k2 doesn't sign after its start: %q", tok2)
	}
	got, err := r.Verify(tok)
	if err != nil || got.Repo != 7 || got.Principal != 3 || got.Generation != 42 {
		t.Fatalf("verify across rotation: %+v %v", got, err)
	}
	// Expired tokens are refused; the client restarts the fetch.
	clock.Advance(10 * time.Minute)
	if _, err := r.Verify(tok); !errors.Is(err, ErrExpiredToken) {
		t.Fatalf("expired token: %v", err)
	}
	// Tampering.
	tok3, _ := r.Sign(Claims{Repo: 1, Expires: clock.Now().Add(time.Hour)})
	body, rest, _ := strings.Cut(tok3, ".")
	forged := strings.Replace(body, body[len(body)-2:], "AA", 1) + "." + rest
	if _, err := r.Verify(forged); !errors.Is(err, ErrBadToken) {
		t.Fatalf("forged token: %v", err)
	}
	if _, err := r.Verify("nonsense"); !errors.Is(err, ErrBadToken) {
		t.Fatalf("nonsense: %v", err)
	}
}

func TestRingRetiredKey(t *testing.T) {
	clock := clockwork.NewFakeClock()
	t0 := clock.Now()
	r := NewRing(clock)
	r.Set([]RouterKey{{KID: "old", Secret: []byte("s"), NotBefore: t0, NotAfter: t0.Add(time.Hour)}})
	tok, err := r.Sign(Claims{Expires: t0.Add(24 * time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	clock.Advance(time.Hour)
	if _, err := r.Verify(tok); !errors.Is(err, ErrUnknownKey) {
		t.Fatalf("token from a retired key: %v", err)
	}
	r.Set(nil) // the key row was deleted
	if _, err := r.Verify(tok); !errors.Is(err, ErrUnknownKey) {
		t.Fatalf("token from a deleted key: %v", err)
	}
	if r.Len() != 0 {
		t.Fatal("ring not empty")
	}
}
