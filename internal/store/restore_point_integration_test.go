//go:build integration

package store_test

import (
	"errors"
	"regexp"
	"strings"
	"testing"

	"github.com/hyperspike/gitdb/internal/adminapi"
	"github.com/hyperspike/gitdb/internal/auth"
	"github.com/hyperspike/gitdb/internal/store"
)

// AdminService.CreateRestorePoint: a site admin names a WAL location, which comes back with
// its segment and timeline, and is audited; anyone else is refused, and so is a bad name.
func TestCreateRestorePoint(t *testing.T) {
	d := srv.NewDB(t)
	s := seedData(t, d)
	as := store.AdminStore{Pool: d.Pool(t, "gitdb_router")}
	alice := &auth.Principal{ID: s.alice}

	if _, err := as.CreateRestorePoint(ctx(t), alice, "hagane-2026-12-26T10:00:00Z"); !errors.Is(err, adminapi.ErrForbidden) {
		t.Fatalf("not a site admin: %v", err)
	}
	if _, err := as.WALArchive(ctx(t), alice); !errors.Is(err, adminapi.ErrForbidden) {
		t.Fatalf("archive, not a site admin: %v", err)
	}
	if _, err := d.Super.Exec(ctx(t), `UPDATE principals SET is_site_admin = true WHERE id = $1`, s.alice); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"", "has space", "ünïcode", strings.Repeat("a", 64)} {
		if _, err := as.CreateRestorePoint(ctx(t), alice, name); !errors.Is(err, adminapi.ErrInvalid) {
			t.Errorf("name %q: %v", name, err)
		}
	}
	rp, err := as.CreateRestorePoint(ctx(t), alice, "hagane-2026-12-26T10:00:00Z")
	if err != nil {
		t.Fatal(err)
	}
	if !regexp.MustCompile(`^[0-9A-F]+/[0-9A-F]+$`).MatchString(rp.LSN) {
		t.Errorf("lsn %q", rp.LSN)
	}
	if len(rp.WALFile) != 24 || rp.Timeline < 1 {
		t.Errorf("wal file %q, timeline %d", rp.WALFile, rp.Timeline)
	}
	if rp.Created.IsZero() {
		t.Error("no time")
	}
	var archiving bool
	if err := d.Super.QueryRow(ctx(t), `SELECT current_setting('archive_mode') <> 'off'`).Scan(&archiving); err != nil {
		t.Fatal(err)
	}
	if rp.Archiving != archiving {
		t.Errorf("archiving %v, want %v", rp.Archiving, archiving)
	}
	var n int
	if err := d.Super.QueryRow(ctx(t), `SELECT count(*) FROM audit_log WHERE action = 'restore_point.create'
		AND actor_id = $1 AND target->>'lsn' = $2`, s.alice, rp.LSN).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Errorf("%d audit rows", n)
	}
	w, err := as.WALArchive(ctx(t), alice)
	if err != nil {
		t.Fatal(err)
	}
	if w.Archiving != archiving || len(w.CurrentWALFile) != 24 || w.CurrentWALFile < rp.WALFile || w.Now.IsZero() {
		t.Errorf("archive %+v after %s", w, rp.WALFile)
	}
}
