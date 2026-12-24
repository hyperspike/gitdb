//go:build integration

package store_test

import (
	"context"
	"errors"
	"strconv"
	"testing"
	"time"

	"github.com/hyperspike/gitdb/internal/auth"
	"github.com/hyperspike/gitdb/internal/router"
	"github.com/hyperspike/gitdb/internal/store"
)

// M5.E2: the router writes git access records of every org in one statement and reads them
// back under the org fence, newest first with filters, or in cursor batches; every org's
// need a site admin; the reconciler prunes past retention and records how far.
func TestGitAccessStore(t *testing.T) {
	d := srv.NewDB(t)
	c := context.Background()
	if _, err := d.Super.Exec(c, `
		INSERT INTO orgs (id, name) VALUES (1, 'acme'), (2, 'other');
		INSERT INTO principals (id, kind, name, is_site_admin) VALUES (1, 'user', 'alice', false), (2, 'user', 'root', true);
		INSERT INTO repos (id, org_id, path) VALUES (10, 1, 'acme/api'), (20, 2, 'other/x');`); err != nil {
		t.Fatal(err)
	}
	s := store.RouterStore{Pool: d.Pool(t, "gitdb_router")}
	now := time.Now().UTC().Truncate(time.Microsecond)
	recs := []router.GitAccess{
		{At: now.Add(-3 * time.Minute), Org: 1, Repo: 10, RepoPath: "acme/api", Principal: 1, Credential: 0, AuthMethod: "token",
			Transport: "http", Service: "upload-pack", Kind: "clone", Wants: 3, Shallow: true, BytesIn: 100, BytesOut: 2000,
			Duration: 1500 * time.Microsecond, Outcome: "ok", ClientIP: "192.0.2.1", UserAgent: "git/2.47", GitProtocol: "version=2", Node: "n1"},
		{At: now.Add(-2 * time.Minute), Org: 1, Repo: 10, RepoPath: "acme/api", Transport: "http", Service: "upload-pack", Kind: "auth",
			Outcome: "refused", Reason: "unauthenticated", Detail: "credentials required"},
		{At: now.Add(-time.Minute), Org: 2, Repo: 20, RepoPath: "other/x", Principal: 1, Transport: "ssh", Service: "receive-pack",
			Kind: "push", Outcome: "refused", Reason: "ref_rule", Ref: "refs/heads/main", Detail: "protected"},
		{At: now, RepoPath: "acme/nope", Transport: "http", Service: "upload-pack", Kind: "auth", Outcome: "refused", Reason: "not_found"},
	}
	if err := s.RecordGitAccess(c, recs); err != nil {
		t.Fatal(err)
	}
	h, err := s.EventHorizon(c)
	if err != nil {
		t.Fatal(err)
	}
	alice, root := &auth.Principal{ID: 1, Method: "token"}, &auth.Principal{ID: 2, Method: "token"}

	// Org 1's batch, in id order, with every field back.
	got, err := s.GitAccessEvents(c, router.EventQuery{Org: 1, Actor: alice, Lo: 0, Hi: h, Limit: 10})
	if err != nil || len(got) != 2 {
		t.Fatalf("org events: %+v %v", got, err)
	}
	if a, w := got[0], recs[0]; a.ID == 0 || !a.At.Equal(w.At) || a.Repo != 10 || a.Wants != 3 || !a.Shallow || a.Duration != w.Duration ||
		a.ClientIP != w.ClientIP || a.UserAgent != w.UserAgent || a.GitProtocol != w.GitProtocol || a.Node != "n1" || a.Principal != 1 {
		t.Fatalf("first record %+v", a)
	}
	if got[1].ID <= got[0].ID || got[1].Principal != 0 || got[1].Reason != "unauthenticated" {
		t.Fatalf("second record %+v", got[1])
	}
	if got, err := s.GitAccessEvents(c, router.EventQuery{Org: 1, Repo: 10, Actor: alice, Lo: 0, Hi: h, After: got[0].ID, Limit: 10}); err != nil || len(got) != 1 {
		t.Fatalf("repo events after the first: %+v %v", got, err)
	}
	// Every org's: a site admin only, and it has the unresolved path's record too.
	if _, err := s.GitAccessEvents(c, router.EventQuery{Actor: alice, Lo: 0, Hi: h, Limit: 10}); !errors.Is(err, router.ErrForbidden) {
		t.Fatalf("every org's events for alice: %v", err)
	}
	all, err := s.GitAccessEvents(c, router.EventQuery{Actor: root, Lo: 0, Hi: h, Limit: 10})
	if err != nil || len(all) != 4 || all[3].Org != 0 || all[3].Repo != 0 || all[3].RepoPath != "acme/nope" {
		t.Fatalf("every org's events: %+v %v", all, err)
	}
	if got, err := s.GitAccessEvents(c, router.EventQuery{Actor: root, Lo: h, Hi: h, Limit: 10}); err != nil || len(got) != 0 {
		t.Fatalf("an empty batch: %+v %v", got, err)
	}

	// Lists: newest first, filtered, paged by id.
	list := func(q router.GitAccessQuery) []router.GitAccess {
		t.Helper()
		if q.Limit == 0 {
			q.Limit = 10
		}
		got, err := s.ListGitAccess(c, q)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	ids := func(rs []router.GitAccess) string {
		out := ""
		for _, r := range rs {
			out += strconv.FormatInt(r.ID-all[0].ID, 10)
		}
		return out
	}
	for _, x := range []struct {
		q    router.GitAccessQuery
		want string
	}{
		{router.GitAccessQuery{Actor: root}, "3210"},
		{router.GitAccessQuery{Actor: root, Principal: 1}, "20"},
		{router.GitAccessQuery{Actor: root, Outcome: "refused"}, "321"},
		{router.GitAccessQuery{Actor: root, Since: now.Add(-2 * time.Minute), Until: now}, "21"},
		{router.GitAccessQuery{Actor: root, Before: all[2].ID, Limit: 1}, "1"},
		{router.GitAccessQuery{Org: 1, Actor: alice}, "10"},
		{router.GitAccessQuery{Org: 1, Repo: 10, Actor: alice, Outcome: "ok"}, "0"},
		{router.GitAccessQuery{Org: 2, Actor: alice, Since: now.Add(-time.Minute)}, "2"},
	} {
		if got := ids(list(x.q)); got != x.want {
			t.Errorf("list %+v = %s, want %s", x.q, got, x.want)
		}
	}
	if _, err := s.ListGitAccess(c, router.GitAccessQuery{Actor: alice, Limit: 1}); !errors.Is(err, router.ErrForbidden) {
		t.Fatalf("every org's list for alice: %v", err)
	}

	// Retention: the reconciler deletes what is older than the age, and git_access_pruned
	// rises to their xid, so a cursor at or below it is known to have lost them.
	if p, err := s.GitAccessPruned(c); err != nil || p != 0 {
		t.Fatalf("pruned before any prune: %d %v", p, err)
	}
	if _, err := d.Super.Exec(c, `UPDATE git_access SET at = now() - interval '8 days' WHERE id IN ($1, $2)`, all[0].ID, all[1].ID); err != nil {
		t.Fatal(err)
	}
	rs := store.ReconcilerStore{Pool: d.Pool(t, "gitdb_reconciler")}
	n, err := rs.PruneGitAccess(c, 7*24*time.Hour, 1)
	if err != nil || n != 1 {
		t.Fatalf("prune one: %d %v", n, err)
	}
	if n, err = rs.PruneGitAccess(c, 7*24*time.Hour, 10); err != nil || n != 1 {
		t.Fatalf("prune the rest: %d %v", n, err)
	}
	if n, err = rs.PruneGitAccess(c, 7*24*time.Hour, 10); err != nil || n != 0 {
		t.Fatalf("prune again: %d %v", n, err)
	}
	p, err := s.GitAccessPruned(c)
	if err != nil || p == 0 || p >= h {
		t.Fatalf("pruned = %d (horizon %d), %v", p, h, err)
	}
	if got := ids(list(router.GitAccessQuery{Actor: root})); got != "32" {
		t.Fatalf("after the prune: %s", got)
	}
	// The router can't prune, nor change a record.
	if _, err := s.Pool.Exec(c, `DELETE FROM git_access`); !isPerm(err) {
		t.Fatalf("router delete: %v", err)
	}
	if _, err := s.Pool.Exec(c, `UPDATE git_access_pruned SET xid = '0'`); !isPerm(err) {
		t.Fatalf("router moves the pruned mark: %v", err)
	}
}
