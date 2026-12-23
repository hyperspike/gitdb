//go:build integration

package store_test

import (
	"bytes"
	"context"
	"errors"
	"testing"

	"github.com/hyperspike/gitdb/internal/auth"
	"github.com/hyperspike/gitdb/internal/router"
	"github.com/hyperspike/gitdb/internal/store"
	"github.com/hyperspike/gitdb/internal/transport"
)

func oid(b byte) []byte { return bytes.Repeat([]byte{b}, 20) }

// The §4.1 CAS: per-command results for ordinary pushes, all-or-nothing for atomic ones, and
// the commit-time re-checks.
func TestRouterStoreCommit(t *testing.T) {
	d := srv.NewDB(t)
	ctx := context.Background()
	if _, err := d.Super.Exec(ctx, `
		INSERT INTO orgs (id, name) VALUES (1, 'acme'), (2, 'other');
		INSERT INTO principals (id, kind, name) VALUES (1, 'user', 'alice'), (2, 'user', 'bob');
		INSERT INTO repos (id, org_id, path) VALUES (10, 1, 'acme/api'), (20, 2, 'other/x');
		INSERT INTO grants (principal_id, org_id, role) VALUES (1, 1, 'write'), (2, 1, 'read');`); err != nil {
		t.Fatal(err)
	}
	s := store.RouterStore{Pool: d.Pool(t, "gitdb_router")}
	repo, err := s.ResolveRepo(ctx, "acme/api")
	if err != nil || repo.ID != 10 || repo.Org != 1 || repo.Head != "refs/heads/main" {
		t.Fatalf("resolve: %+v %v", repo, err)
	}
	if _, err := s.ResolveRepo(ctx, "acme/nope"); !errors.Is(err, router.ErrNotFound) {
		t.Fatalf("missing repo: %v", err)
	}
	if _, err := s.ResolveRepo(ctx, "nope/api"); !errors.Is(err, router.ErrNotFound) {
		t.Fatalf("missing org: %v", err)
	}
	alice := &auth.Principal{ID: 1, Method: "token"}
	var seq byte
	commit := func(p *auth.Principal, atomic bool, cmds ...router.CommitCommand) (router.CommitResult, error) {
		t.Helper()
		seq++
		tx := transport.TxID{6: 0x40, 8: 0x80, 15: seq}
		if err := s.BeginTxn(ctx, repo, tx, "r1", 0, 0); err != nil {
			t.Fatal(err)
		}
		if err := s.MarkPromoted(ctx, repo, tx, []transport.NodeID{"n1", "n2"}); err != nil {
			t.Fatal(err)
		}
		return s.Commit(ctx, router.CommitRequest{Repo: repo, Tx: tx, Principal: p, Commands: cmds, Atomic: atomic})
	}

	res, err := commit(alice, false, router.CommitCommand{Name: "refs/heads/main", New: oid(1)}, router.CommitCommand{Name: "refs/heads/dev", New: oid(2)})
	if err != nil || res.Generation != 1 || res.Stale[0] || res.Stale[1] {
		t.Fatalf("create: %+v %v", res, err)
	}
	// One stale, one good: the good one commits alone.
	res, err = commit(alice, false, router.CommitCommand{Name: "refs/heads/main", Old: oid(9), New: oid(3)}, router.CommitCommand{Name: "refs/heads/dev", Old: oid(2), New: oid(4)})
	if err != nil || res.Generation != 2 || !res.Stale[0] || res.Stale[1] {
		t.Fatalf("mixed: %+v %v", res, err)
	}
	// Atomic with a stale command: nothing commits, generation stays.
	res, err = commit(alice, true, router.CommitCommand{Name: "refs/heads/main", Old: oid(1), New: oid(5)}, router.CommitCommand{Name: "refs/heads/dev", Old: oid(9)})
	if err != nil || res.Generation != 0 || !res.Stale[1] {
		t.Fatalf("atomic: %+v %v", res, err)
	}
	// Create over an existing ref is stale; delete works.
	res, err = commit(alice, false, router.CommitCommand{Name: "refs/heads/main", New: oid(6)}, router.CommitCommand{Name: "refs/heads/dev", Old: oid(4)})
	if err != nil || res.Generation != 3 || !res.Stale[0] || res.Stale[1] {
		t.Fatalf("create-existing/delete: %+v %v", res, err)
	}
	gen, refs, err := s.Refs(ctx, repo)
	if err != nil || gen != 3 || len(refs) != 1 || refs[0].Name != "refs/heads/main" || !bytes.Equal(refs[0].Target, oid(1)) {
		t.Fatalf("refs: %d %+v %v", gen, refs, err)
	}
	// Commit-time re-checks: a reader, then a read-only repo.
	if _, err := commit(&auth.Principal{ID: 2, Method: "token"}, false, router.CommitCommand{Name: "refs/heads/x", New: oid(7)}); !errors.Is(err, router.ErrForbidden) {
		t.Fatalf("reader commit: %v", err)
	}
	if _, err := d.Super.Exec(ctx, `UPDATE repos SET read_only = true WHERE id = 10`); err != nil {
		t.Fatal(err)
	}
	if _, err := commit(alice, false, router.CommitCommand{Name: "refs/heads/x", New: oid(7)}); !errors.Is(err, router.ErrReadOnly) {
		t.Fatalf("read-only commit: %v", err)
	}
	var open, committed int
	if err := d.Super.QueryRow(ctx, `SELECT count(*) FILTER (WHERE finished_at IS NULL), count(*) FILTER (WHERE state = 'committed') FROM txns`).Scan(&open, &committed); err != nil {
		t.Fatal(err)
	}
	if committed != 3 || open != 2 { // the two refused commits leave their txns for the caller to abort
		t.Fatalf("txns: open=%d committed=%d", open, committed)
	}
}
