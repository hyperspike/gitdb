package app

import (
	"testing"
	"time"
)

// /readyz's router check: PostgreSQL reached within ready_pg_grace, and not draining.
func TestDrainReady(t *testing.T) {
	d := &drain{grace: 5 * time.Second}
	if d.ready() {
		t.Error("ready before PostgreSQL was ever reached")
	}
	d.lastPG.Store(time.Now().Add(-2 * time.Second).UnixNano())
	if !d.ready() {
		t.Error("not ready 2s after a ping, within the 5s grace")
	}
	d.lastPG.Store(time.Now().Add(-6 * time.Second).UnixNano())
	if d.ready() {
		t.Error("ready 6s after the last ping, past the grace")
	}
	d.lastPG.Store(time.Now().UnixNano())
	d.draining.Store(true)
	if d.ready() {
		t.Error("ready while draining")
	}
}
