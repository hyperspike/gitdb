package auth

import (
	"context"
	"fmt"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jonboulle/clockwork"
)

func TestTokens(t *testing.T) {
	seen := map[string]bool{}
	for _, k := range []TokenKind{Personal, Service, Session} {
		tok, lookup, err := NewToken(k)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.HasPrefix(tok, "gdb_"+string(k)+"_") || len(lookup) != 32 || seen[tok] {
			t.Fatalf("%q", tok)
		}
		seen[tok] = true
		if got, err := ParseToken(tok); err != nil || got != k {
			t.Fatalf("parse %q: %v %v", tok, got, err)
		}
		// Any single-character change breaks the checksum.
		for i := len("gdb_xxx_"); i < len(tok); i += 7 {
			b := []byte(tok)
			b[i] = alphabet[(strings.IndexByte(alphabet, b[i])+1)%62]
			if _, err := ParseToken(string(b)); err == nil {
				t.Fatalf("mutated token at %d accepted", i)
			}
		}
	}
	for _, bad := range []string{"", "gdb_pat_", "ghp_abc", "gdb_xyz_" + strings.Repeat("a", 49), "gdb_pat_" + strings.Repeat("-", 49)} {
		if _, err := ParseToken(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestCredentials(t *testing.T) {
	r := httptest.NewRequest("GET", "/", nil)
	if _, ok := Credentials(r); ok {
		t.Fatal("no credentials")
	}
	r.SetBasicAuth("anything", "secret")
	if s, ok := Credentials(r); !ok || s != "secret" {
		t.Fatal(s, ok)
	}
	r = httptest.NewRequest("GET", "/", nil)
	r.Header.Set("Authorization", "Bearer  tok ")
	if s, ok := Credentials(r); !ok || s != "tok" {
		t.Fatal(s, ok)
	}
}

type fakeStore struct {
	mu      sync.Mutex
	creds   map[string]Principal
	cas     map[string]SSHCA
	users   map[string]int64
	revoked map[string]bool
	roles   map[int64]Role
	lookups int
	roleQs  int
	touches int
}

func (f *fakeStore) LookupCredential(_ context.Context, lookup []byte) (Principal, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lookups++
	p, ok := f.creds[string(lookup)]
	return p, ok, nil
}

func (f *fakeStore) LookupSSHCA(_ context.Context, fp string) (SSHCA, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	ca, ok := f.cas[fp]
	return ca, ok, nil
}

func (f *fakeStore) LookupCertUser(_ context.Context, _ int64, name, keyID string, serial int64) (int64, bool, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lookups++
	id, ok := f.users[name]
	return id, f.revoked[keyID] || f.revoked[fmt.Sprint(serial)], ok, nil
}

func (f *fakeStore) TouchCredential(context.Context, int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.touches++
	return nil
}

func (f *fakeStore) EffectiveRole(_ context.Context, _, repo int64, _ *Principal) (Role, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.roleQs++
	return f.roles[repo], nil
}

func TestAuthenticatorCaches(t *testing.T) {
	clock := clockwork.NewFakeClock()
	tok, lookup, _ := NewToken(Personal)
	unknown, _, _ := NewToken(Personal)
	fs := &fakeStore{creds: map[string]Principal{string(lookup): {ID: 7, CredentialID: 70}}}
	a := NewAuthenticator(fs, 30*time.Second, clock)
	ctx := context.Background()
	for range 3 {
		p, err := a.Authenticate(ctx, tok)
		if err != nil || p.ID != 7 || p.Method != "token" {
			t.Fatal(p, err)
		}
	}
	if _, err := a.Authenticate(ctx, unknown); err != ErrUnauthenticated {
		t.Fatal(err)
	}
	if _, err := a.Authenticate(ctx, "gdb_pat_typo"); err != ErrUnauthenticated {
		t.Fatal(err)
	}
	if fs.lookups != 2 || fs.touches != 1 {
		t.Fatalf("lookups %d touches %d (malformed tokens must not reach the store)", fs.lookups, fs.touches)
	}
	// Revocation takes effect once the cache entry expires.
	delete(fs.creds, string(lookup))
	clock.Advance(31 * time.Second)
	if _, err := a.Authenticate(ctx, tok); err != ErrUnauthenticated {
		t.Fatal("revoked token still accepted after the TTL")
	}
}

func TestAuthorizer(t *testing.T) {
	clock := clockwork.NewFakeClock()
	fs := &fakeStore{roles: map[int64]Role{1: Write}}
	z := NewAuthorizer(fs, 30*time.Second, clock)
	ctx := context.Background()
	p := &Principal{ID: 7}
	for range 3 {
		if r, err := z.Role(ctx, 1, 1, false, p); err != nil || r != Write {
			t.Fatal(r, err)
		}
	}
	if r, _ := z.Role(ctx, 1, 2, false, p); r != NoAccess {
		t.Fatal(r)
	}
	if r, _ := z.Role(ctx, 1, 2, true, nil); r != Read {
		t.Fatal("anonymous on public repo:", r)
	}
	if r, _ := z.Role(ctx, 1, 2, false, nil); r != NoAccess {
		t.Fatal("anonymous on private repo:", r)
	}
	if fs.roleQs != 2 {
		t.Fatalf("role queries %d", fs.roleQs)
	}
	clock.Advance(31 * time.Second)
	_, _ = z.Role(ctx, 1, 1, false, p)
	if fs.roleQs != 3 {
		t.Fatal("cache not expired")
	}
}

func TestSSHKeyIsNotAToken(t *testing.T) {
	clock := clockwork.NewFakeClock()
	tok, lookup, _ := NewToken(Personal)
	fp := []byte("0123456789abcdef0123456789abcdef")
	fs := &fakeStore{creds: map[string]Principal{
		string(lookup): {ID: 1, CredentialID: 10, Method: "token"},
		string(fp):     {ID: 2, CredentialID: 20, Method: "ssh_key"},
	}}
	a := NewAuthenticator(fs, time.Minute, clock)
	ctx := context.Background()
	if p, err := a.SSHKey(ctx, fp); err != nil || p.ID != 2 || p.Method != "ssh_key" {
		t.Fatalf("ssh key: %+v %v", p, err)
	}
	// A token's lookup presented as a key fingerprint is unknown, and the other way round.
	if _, err := a.SSHKey(ctx, lookup); err != ErrUnauthenticated {
		t.Fatalf("token as ssh key: %v", err)
	}
	if p, err := a.Authenticate(ctx, tok); err != nil || p.ID != 1 {
		t.Fatalf("token: %+v %v", p, err)
	}
}

func TestSSHCertUser(t *testing.T) {
	clock := clockwork.NewFakeClock()
	fs := &fakeStore{
		cas:     map[string]SSHCA{"SHA256:ca": {IssuerID: 5, PrincipalPattern: "acme-*", OrgID: 9}},
		users:   map[string]int64{"acme-alice": 3, "bob": 4, "acme-carol": 6},
		revoked: map[string]bool{"carol-laptop": true, "77": true},
	}
	a := NewAuthenticator(fs, time.Minute, clock)
	ctx := context.Background()
	if ca, err := a.SSHCA(ctx, "SHA256:nope"); ca != nil || err != nil {
		t.Fatalf("unknown CA: %v %v", ca, err)
	}
	ca, err := a.SSHCA(ctx, "SHA256:ca")
	if err != nil || ca == nil {
		t.Fatal(ca, err)
	}
	p, err := a.SSHCertUser(ctx, ca, "acme-alice", "alice-laptop", 1)
	if err != nil || p.ID != 3 || p.Method != "ssh_cert" || p.OrgLimit != 9 || p.CredentialID != 0 || p.Subject != "ssh_ca:SHA256:ca" {
		t.Fatalf("alice: %+v %v", p, err)
	}
	for name, c := range map[string]struct {
		user, keyID string
		serial      uint64
	}{
		"pattern":        {"bob", "bob", 2},
		"no such user":   {"acme-dave", "dave", 3},
		"revoked key id": {"acme-carol", "carol-laptop", 4},
		"revoked serial": {"acme-carol", "carol-desktop", 77},
	} {
		if _, err := a.SSHCertUser(ctx, ca, c.user, c.keyID, c.serial); err != ErrUnauthenticated {
			t.Errorf("%s: %v", name, err)
		}
	}
	// An org CA's user gets nothing outside the org, without asking PG.
	z := NewAuthorizer(fs, time.Minute, clock)
	before := fs.roleQs
	if r, err := z.Role(ctx, 10, 100, true, p); r != NoAccess || err != nil || fs.roleQs != before {
		t.Fatalf("other org: %v %v", r, err)
	}
}
