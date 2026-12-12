//go:build integration

package store_test

import (
	"context"
	"testing"

	"github.com/hyperspike/gitdb/internal/store"
)

// 0006's backfill: personal orgs where the login is free, membership from org grants and
// teams, and nothing for repo-only grants.
func TestOrgMembersBackfill(t *testing.T) {
	ctx := context.Background()
	db := srv.NewEmptyDB(t)
	if err := store.MigrateTo(ctx, db.DSN("postgres"), 5); err != nil {
		t.Fatal(err)
	}
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := db.Super.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	exec(`INSERT INTO orgs (name) VALUES ('acme'), ('bob')`)
	exec(`INSERT INTO principals (kind, name) VALUES ('user', 'alice'), ('user', 'bob'), ('user', 'carol'), ('user', 'dave')`)
	exec(`INSERT INTO principals (kind, name, owner_org_id) SELECT 'service', 'acme/ci', id FROM orgs WHERE name = 'acme'`)
	exec(`INSERT INTO repos (org_id, path) SELECT id, 'acme/api' FROM orgs WHERE name = 'acme'`)
	exec(`INSERT INTO grants (principal_id, org_id, role) SELECT p.id, o.id, 'write' FROM principals p, orgs o WHERE p.name = 'alice' AND o.name = 'acme'`)
	exec(`INSERT INTO grants (principal_id, org_id, role) SELECT p.id, o.id, 'read' FROM principals p, orgs o WHERE p.name = 'acme/ci' AND o.name = 'acme'`)
	exec(`INSERT INTO grants (principal_id, repo_id, role) SELECT p.id, r.id, 'read' FROM principals p, repos r WHERE p.name = 'dave'`)
	exec(`INSERT INTO teams (org_id, name) SELECT id, 'eng' FROM orgs WHERE name = 'acme'`)
	exec(`INSERT INTO team_members (team_id, principal_id, source) SELECT t.id, p.id, 'idp' FROM teams t, principals p WHERE p.name = 'carol'`)
	if _, err := store.Migrate(ctx, db.DSN("postgres")); err != nil {
		t.Fatal(err)
	}

	members := map[string]string{}
	rows, err := db.Super.Query(ctx, `SELECT o.name || ':' || p.name, m.source FROM org_members m
		JOIN orgs o ON o.id = m.org_id JOIN principals p ON p.id = m.principal_id`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			t.Fatal(err)
		}
		members[k] = v
	}
	want := map[string]string{
		"alice:alice": "personal", "carol:carol": "personal", "dave:dave": "personal",
		"acme:alice": "grant", "acme:carol": "idp",
	}
	if len(members) != len(want) {
		t.Fatalf("members %v, want %v", members, want)
	}
	for k, v := range want {
		if members[k] != v {
			t.Errorf("%s: %q, want %q", k, members[k], v)
		}
	}
	// bob's login was taken by an org: no personal org, and the org isn't made his.
	var personal *int64
	if err := db.Super.QueryRow(ctx, `SELECT personal_principal_id FROM orgs WHERE name = 'bob'`).Scan(&personal); err != nil || personal != nil {
		t.Fatalf("org bob: %v %v", personal, err)
	}
	// A personal org's user administers it.
	var role string
	if err := db.Super.QueryRow(ctx, `SELECT g.role FROM grants g JOIN orgs o ON o.id = g.org_id
		JOIN principals p ON p.id = g.principal_id WHERE o.name = 'alice' AND p.name = 'alice'`).Scan(&role); err != nil || role != "admin" {
		t.Fatalf("alice on alice: %q %v", role, err)
	}
}
