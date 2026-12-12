//go:build integration

package store_test

import (
	"testing"
)

// M4.B5, principal erasure (design §11.10): the name becomes erased-<id>, OIDC identities and
// credentials are deleted, and ref_log, audit_log and secret_findings keep only the surrogate
// id: their credential references are cleared, and the login appears nowhere.
func TestPrincipalErasure(t *testing.T) {
	db := srv.NewDB(t)
	s := seedData(t, db)
	for _, q := range []string{
		`UPDATE ref_log SET credential_id = $2 WHERE principal_id = $1`,
		`UPDATE audit_log SET credential_id = $2 WHERE actor_id = $1`,
		`UPDATE secret_findings SET credential_id = $2 WHERE principal_id = $1`,
		`INSERT INTO oidc_identities (issuer, subject, principal_id) VALUES ('https://idp', 'alice@example.com', $1)`,
	} {
		args := []any{s.alice}
		if len(q) > 0 && q[0] == 'U' {
			args = append(args, s.tokAlice)
		}
		if _, err := db.Super.Exec(ctx(t), q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	// A personal org named after the login, with a repo.
	var personal int64
	if err := db.Super.QueryRow(ctx(t), `INSERT INTO orgs (name, personal_principal_id) VALUES ('alice', $1) RETURNING id`, s.alice).Scan(&personal); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Super.Exec(ctx(t), `INSERT INTO repos (org_id, path) VALUES ($1, 'alice/dotfiles')`, personal); err != nil {
		t.Fatal(err)
	}

	mig := db.Conn(t, "gitdb_migrator")
	if _, err := mig.Exec(ctx(t), `SELECT gitdb.erase_principal($1)`, s.alice); err != nil {
		t.Fatal(err)
	}
	if _, err := mig.Exec(ctx(t), `SELECT gitdb.erase_principal($1)`, s.alice); err == nil {
		t.Fatal("erasing twice succeeded")
	}
	if _, err := mig.Exec(ctx(t), `SELECT gitdb.erase_principal(-1)`); err == nil {
		t.Fatal("erased the system:restore principal")
	}

	count := func(q string, args ...any) int {
		t.Helper()
		var n int
		if err := db.Super.QueryRow(ctx(t), q, args...).Scan(&n); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		return n
	}
	if n := count(`SELECT count(*) FROM principals WHERE id = $1 AND name = 'erased-' || id AND erased_at IS NOT NULL`, s.alice); n != 1 {
		t.Fatal("principal not renamed and marked")
	}
	for q, want := range map[string]int{
		`SELECT count(*) FROM credentials WHERE principal_id = $1`:                               0,
		`SELECT count(*) FROM oidc_identities WHERE principal_id = $1`:                           0,
		`SELECT count(*) FROM ref_log WHERE principal_id = $1 AND credential_id IS NULL`:         1,
		`SELECT count(*) FROM audit_log WHERE actor_id = $1 AND credential_id IS NULL`:           1,
		`SELECT count(*) FROM secret_findings WHERE principal_id = $1 AND credential_id IS NULL`: 1,
		`SELECT count(*) FROM credentials WHERE principal_id <> $1`:                              1, // bob's token stays
	} {
		if n := count(q, s.alice); n != want {
			t.Errorf("%s = %d, want %d", q, n, want)
		}
	}
	// The login is gone from everything that might show it.
	for _, q := range []string{
		`SELECT count(*) FROM principals WHERE name LIKE '%alice%'`,
		`SELECT count(*) FROM orgs WHERE name LIKE '%alice%'`,
		`SELECT count(*) FROM repos WHERE path LIKE '%alice%'`,
		`SELECT count(*) FROM audit_log WHERE target::text LIKE '%alice%'`,
		`SELECT count(*) FROM ref_log WHERE updates::text LIKE '%alice%'`,
		`SELECT count(*) FROM oidc_identities WHERE subject LIKE '%alice%'`,
	} {
		if n := count(q); n != 0 {
			t.Errorf("%s = %d after erasure", q, n)
		}
	}
	if n := count(`SELECT count(*) FROM repos WHERE path = 'erased-' || $1::bigint || '/dotfiles'`, s.alice); n != 1 {
		t.Error("the personal org's repo wasn't renamed")
	}
}
