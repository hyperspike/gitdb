package auth

import (
	"context"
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
