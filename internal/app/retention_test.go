package app

import (
	"testing"
	"time"

	"github.com/hyperspike/gitdb/internal/config"
)

func TestCheckRetention(t *testing.T) {
	d := func(x time.Duration) config.Duration { return config.Duration(x) }
	day := 24 * time.Hour
	ok := config.Reconciler{KEKRotation: d(90 * day), BackupRetention: d(30 * day), ErasureWindow: d(7 * day), KEKSnapshotRetention: d(day)}
	if err := checkRetention(ok); err != nil {
		t.Fatalf("defaults refused: %v", err)
	}
	for name, mut := range map[string]func(*config.Reconciler){
		"rotation within retention": func(c *config.Reconciler) { c.KEKRotation = d(30 * day) },
		"snapshots outlive window":  func(c *config.Reconciler) { c.KEKSnapshotRetention = d(7 * day) },
	} {
		c := ok
		mut(&c)
		if err := checkRetention(c); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	off := ok
	off.KEKRotation = 0
	if err := checkRetention(off); err != nil {
		t.Errorf("rotation off refused: %v", err)
	}
}
