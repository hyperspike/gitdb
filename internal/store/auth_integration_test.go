//go:build integration

package store_test

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/hyperspike/gitdb/internal/auth"
	"github.com/hyperspike/gitdb/internal/store"
	"github.com/hyperspike/gitdb/internal/store/db"
)

func TestAuthStore(t *testing.T) {
	d := srv.NewDB(t)
	ctx := context.Background()
	tok, lookup, _ := auth.NewToken(auth.Personal)
	scoped, scopedLookup, _ := auth.NewToken(auth.Service)
	revoked, revokedLookup, _ := auth.NewToken(auth.Personal)
	_ = scoped
	if _, err := d.Super.Exec(ctx, `
		INSERT INTO orgs (id, name) VALUES (1, 'acme'), (2, 'other');
		INSERT INTO principals (id, kind, name) VALUES (1, 'user', 'alice');
		INSERT INTO principals (id, kind, name, owner_org_id) VALUES (2, 'service', 'acme/ci', 1);
		INSERT INTO repos (id, org_id, path) VALUES (10, 1, 'acme/api'), (11, 1, 'acme/web'), (20, 2, 'other/x');
		INSERT INTO repos (id, org_id, path, public_read) VALUES (21, 2, 'other/pub', true);
		INSERT INTO grants (principal_id, org_id, role) VALUES (1, 1, 'write'), (2, 1, 'admin');`); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		principal int
		lookup    []byte
		extra     string
	}{
		{1, lookup, ""},
		{2, scopedLookup, `, scope = '{"repos":[10],"max_role":"write"}'`},
		{1, revokedLookup, ", revoked_at = now()"},
	} {
		if _, err := d.Super.Exec(ctx, `INSERT INTO credentials (principal_id, kind, lookup, expires_at) VALUES ($1, 'token', $2, now() + interval '1 day')`, c.principal, c.lookup); err != nil {
			t.Fatal(err)
		}
		if c.extra != "" {
			if _, err := d.Super.Exec(ctx, `UPDATE credentials SET principal_id = principal_id`+c.extra+` WHERE lookup = $1`, c.lookup); err != nil {
				t.Fatal(err)
			}
		}
	}
	_, _ = tok, revoked
	s := store.AuthStore{Pool: d.Pool(t, "gitdb_router")}

	alice, ok, err := s.LookupCredential(ctx, lookup)
	if err != nil || !ok || alice.ID != 1 || alice.Kind != "user" || alice.ExpiresAt.IsZero() {
		t.Fatalf("lookup: %+v %v %v", alice, ok, err)
	}
	if _, ok, err := s.LookupCredential(ctx, revokedLookup); ok || err != nil {
		t.Fatalf("revoked: %v %v", ok, err)
	}
	ci, ok, err := s.LookupCredential(ctx, scopedLookup)
	if err != nil || !ok || ci.Scope.MaxRole != "write" || len(ci.Scope.Repos) != 1 {
		t.Fatalf("scoped: %+v %v %v", ci, ok, err)
	}

	for _, c := range []struct {
		name      string
		org, repo int64
		p         *auth.Principal
		want      auth.Role
	}{
		{"org grant", 1, 10, &alice, auth.Write},
		{"other org", 2, 20, &alice, auth.NoAccess},
		{"public repo", 2, 21, &alice, auth.Read},
		{"scope caps admin to write", 1, 10, &ci, auth.Write},
		{"scope excludes repo", 1, 11, &ci, auth.NoAccess},
	} {
		if got, err := s.EffectiveRole(ctx, c.org, c.repo, c.p); err != nil || got != c.want {
			t.Errorf("%s: %v %v, want %v", c.name, got, err, c.want)
		}
	}

	if err := s.TouchCredential(ctx, alice.CredentialID); err != nil {
		t.Fatal(err)
	}
	var touched bool
	if err := d.Super.QueryRow(ctx, `SELECT last_used_at IS NOT NULL FROM credentials WHERE id = $1`, alice.CredentialID).Scan(&touched); err != nil || !touched {
		t.Fatalf("last_used_at not set: %v", err)
	}

	// Resolution: org by name (unfenced), then the repo under that org's context.
	q := db.New(d.Pool(t, "gitdb_router"))
	org, err := q.GetOrgByName(ctx, "acme")
	if err != nil || org != 1 {
		t.Fatal(org, err)
	}
	var repo db.GetRepoByPathRow
	if err := store.SecureTx(ctx, d.Pool(t, "gitdb_router"), org, func(tx pgx.Tx) error {
		var err error
		repo, err = db.New(tx).GetRepoByPath(ctx, "acme/api")
		return err
	}); err != nil || repo.ID != 10 {
		t.Fatalf("resolve: %+v %v", repo, err)
	}
}
