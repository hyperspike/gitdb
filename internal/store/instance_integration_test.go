//go:build integration

package store_test

import (
	"errors"
	"testing"

	"github.com/hyperspike/gitdb/internal/adminapi"
	"github.com/hyperspike/gitdb/internal/auth"
	"github.com/hyperspike/gitdb/internal/router"
	"github.com/hyperspike/gitdb/internal/store"
	"github.com/hyperspike/gitdb/internal/transport"
)

// Migration 0046: a site admin turns gitdb read-only, which every ref CAS refuses with the
// reason; a second source can't take it over or clear it without force; both changes are
// audited, and gitdb-admin reads and sets it as the migrator.
func TestInstanceReadOnly(t *testing.T) {
	d := srv.NewDB(t)
	s := seedData(t, d)
	pool := d.Pool(t, "gitdb_router")
	as := store.AdminStore{Pool: pool}
	rs := store.RouterStore{Pool: pool}
	alice := &auth.Principal{ID: s.alice, Method: "token"}
	mig := d.Conn(t, "gitdb_migrator")

	if _, err := as.SetReadOnly(ctx(t), alice, true, "upgrade", "hagane", false); !errors.Is(err, adminapi.ErrForbidden) {
		t.Fatalf("not a site admin: %v", err)
	}
	if _, err := as.Instance(ctx(t), alice); !errors.Is(err, adminapi.ErrForbidden) {
		t.Fatalf("instance, not a site admin: %v", err)
	}
	if _, err := d.Super.Exec(ctx(t), `UPDATE principals SET is_site_admin = true WHERE id = $1`, s.alice); err != nil {
		t.Fatal(err)
	}
	if _, err := as.SetReadOnly(ctx(t), alice, true, " ", "hagane", false); !errors.Is(err, adminapi.ErrInvalid) {
		t.Fatalf("no reason: %v", err)
	}
	in, err := as.Instance(ctx(t), alice)
	if err != nil || in.ReadOnly || in.SchemaVersion != store.SchemaVersion || in.MinBinary == 0 {
		t.Fatalf("before: %+v %v", in, err)
	}

	commit := func(n byte) error {
		_, err := rs.Commit(ctx(t), router.CommitRequest{Repo: router.Repo{ID: transport.RepoID(s.repoA), Org: s.orgA},
			Tx: transport.TxID{6: 0x40, 8: 0x80, 15: n}, Principal: alice,
			Commands: []router.CommitCommand{{Name: "refs/heads/ro", New: append(make([]byte, 19), n)}}})
		return err
	}
	m, err := as.SetReadOnly(ctx(t), alice, true, "upgrade to 0.43", "hagane", false)
	if err != nil || !m.ReadOnly || m.Reason != "upgrade to 0.43" || m.Source != "hagane" || m.SetBy != "alice" || m.Since.IsZero() {
		t.Fatalf("on: %+v %v", m, err)
	}
	var ro *router.InstanceReadOnlyError
	if err := commit(1); !errors.As(err, &ro) || ro.Reason != "upgrade to 0.43" {
		t.Fatalf("CAS while read-only: %v", err)
	}
	if _, err := rs.SetHead(ctx(t), router.HeadRequest{Repo: router.Repo{ID: transport.RepoID(s.repoA), Org: s.orgA},
		Head: "refs/heads/main", Principal: alice}); !errors.As(err, &ro) {
		t.Fatalf("SetHead while read-only: %v", err)
	}
	if reason, on := store.NewReadOnlyCache(pool, 0).ReadOnly(ctx(t)); !on || reason != "upgrade to 0.43" {
		t.Errorf("cache: %q %v", reason, on)
	}

	// gitdb-admin, as the migrator: on again keeps the first source; off without force
	// leaves Hagane's window alone.
	if m, err := store.SetInstanceReadOnly(ctx(t), mig, true, "gitdb upgrade", "gitdb-admin", "ops", false); err != nil || m.Source != "hagane" || m.Reason != "upgrade to 0.43" {
		t.Fatalf("second on: %+v %v", m, err)
	}
	if m, err := store.SetInstanceReadOnly(ctx(t), mig, false, "", "gitdb-admin", "ops", false); err != nil || !m.ReadOnly {
		t.Fatalf("off from another source: %+v %v", m, err)
	}
	if m, err := store.InstanceMode(ctx(t), mig); err != nil || !m.ReadOnly || m.Source != "hagane" {
		t.Fatalf("status: %+v %v", m, err)
	}
	if m, err := as.SetReadOnly(ctx(t), alice, false, "", "hagane", false); err != nil || m.ReadOnly {
		t.Fatalf("off: %+v %v", m, err)
	}
	// Past the switch, the CAS goes on to its own checks (this txn was never promoted).
	if err := commit(2); errors.As(err, &ro) {
		t.Fatalf("CAS after: %v", err)
	}
	// Forced off clears another source's.
	if _, err := store.SetInstanceReadOnly(ctx(t), mig, true, "gitdb upgrade", "gitdb-admin", "ops", false); err != nil {
		t.Fatal(err)
	}
	if m, err := as.SetReadOnly(ctx(t), alice, false, "", "hagane", true); err != nil || m.ReadOnly {
		t.Fatalf("forced off: %+v %v", m, err)
	}
	var on, off int
	if err := d.Super.QueryRow(ctx(t), `SELECT count(*) FILTER (WHERE action = 'instance.read_only'),
		count(*) FILTER (WHERE action = 'instance.writable') FROM audit_log`).Scan(&on, &off); err != nil {
		t.Fatal(err)
	}
	if on != 2 || off != 2 {
		t.Errorf("audit: %d on, %d off", on, off)
	}
}
