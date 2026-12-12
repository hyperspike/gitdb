package router

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jonboulle/clockwork"

	"github.com/hyperspike/gitdb/internal/transport"
)

func TestBreaker(t *testing.T) {
	clock := clockwork.NewFakeClock()
	b := newBreakers(3, 10*time.Second, clock)
	const n = transport.NodeID("n1")
	fail := func() { b.record(n, transport.ErrUnavailable) }
	open := func() bool { return !b.usable(n) }

	// Answers from a healthy node never count; nor does a caller giving up.
	for range 10 {
		b.record(n, transport.ErrConflict)
		b.record(n, transport.ErrRejected)
		b.record(n, context.Canceled)
	}
	fail()
	fail()
	b.record(n, nil) // success resets the count
	fail()
	fail()
	if open() {
		t.Fatal("open after 2 consecutive failures")
	}
	b.record(n, context.DeadlineExceeded)
	if !open() || b.acquire(n) == nil {
		t.Fatal("not open after 3 consecutive failures")
	}
	if err := b.acquire(n); !errors.Is(err, transport.ErrUnavailable) {
		t.Fatalf("acquire while open: %v", err)
	}

	// Half-open: exactly one probe.
	clock.Advance(10 * time.Second)
	if open() {
		t.Fatal("not usable after the cooldown")
	}
	if err := b.acquire(n); err != nil {
		t.Fatalf("probe: %v", err)
	}
	if b.acquire(n) == nil || !open() {
		t.Fatal("a second probe got through")
	}
	fail() // probe failed: open again for a full cooldown
	clock.Advance(5 * time.Second)
	if !open() {
		t.Fatal("usable 5s after a failed probe")
	}
	clock.Advance(5 * time.Second)
	if err := b.acquire(n); err != nil {
		t.Fatalf("second probe: %v", err)
	}
	b.record(n, nil)
	if open() || b.acquire(n) != nil {
		t.Fatal("still open after a successful probe")
	}

	// A probe handed out but never used expires after another cooldown.
	for range 3 {
		fail()
	}
	clock.Advance(10 * time.Second)
	if err := b.acquire(n); err != nil {
		t.Fatal(err)
	}
	clock.Advance(10 * time.Second)
	if err := b.acquire(n); err != nil {
		t.Fatalf("abandoned probe never expired: %v", err)
	}

	// Disabled.
	off := newBreakers(0, time.Second, clock)
	for range 10 {
		off.record(n, transport.ErrUnavailable)
	}
	if !off.usable(n) || off.acquire(n) != nil {
		t.Fatal("disabled breakers opened")
	}
}
