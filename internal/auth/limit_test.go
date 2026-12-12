package auth

import (
	"context"
	"testing"
	"time"

	"github.com/jonboulle/clockwork"
)

func TestFailureLimiter(t *testing.T) {
	clock := clockwork.NewFakeClock()
	l := NewFailureLimiter(3, time.Second, clock)
	a, b := AddrKey("10.0.0.1:5555"), AddrKey("10.0.0.2:1")
	for range 3 {
		if l.Blocked(a) {
			t.Fatal("blocked within the burst")
		}
		l.Failed(a, SecretKey("gdb_pat_guess123"))
	}
	if !l.Blocked(a) || l.Blocked(b) || !l.Blocked(b, SecretKey("gdb_pat_guess123_more")) {
		t.Fatal("after the burst: the address and the secret prefix are blocked, others aren't")
	}
	clock.Advance(time.Second)
	if l.Blocked(a) {
		t.Fatal("not refilled after one period")
	}
	l.Failed(a)
	if !l.Blocked(a) {
		t.Fatal("one refilled token, used")
	}
	clock.Advance(time.Hour)
	if l.Blocked(a) {
		t.Fatal("not refilled")
	}
	var off *FailureLimiter
	off.Failed(a)
	if off.Blocked(a) || NewFailureLimiter(0, time.Second, clock) != nil {
		t.Fatal("a disabled limiter blocks")
	}
	if AddrKey("[::1]:22") != "addr:[::1]" || AddrKey("host") != "addr:host" || AddrKey("") != "" {
		t.Fatal("AddrKey")
	}
}

type countStore struct {
	Store
	roles, creds int
}

func (s *countStore) EffectiveRole(context.Context, int64, int64, *Principal) (Role, error) {
	s.roles++
	return Write, nil
}

func (s *countStore) LookupCredential(context.Context, []byte) (Principal, bool, error) {
	s.creds++
	return Principal{ID: 7, CredentialID: 70, Method: "ssh_key"}, true, nil
}

func (s *countStore) TouchCredential(context.Context, int64) error { return nil }

func TestInvalidate(t *testing.T) {
	clock := clockwork.NewFakeClock()
	s := &countStore{}
	z := NewAuthorizer(s, time.Hour, clock)
	a := NewAuthenticator(s, time.Hour, clock)
	ctx := context.Background()
	p7, p8 := &Principal{ID: 7, CredentialID: 70}, &Principal{ID: 8}
	role := func(p *Principal, repo int64) {
		if _, err := z.Role(ctx, 1, repo, false, p); err != nil {
			t.Fatal(err)
		}
	}
	warm := func() { role(p7, 1); role(p7, 2); role(p8, 1) }
	for _, tc := range []struct {
		ev     AuthzEvent
		reload int
	}{
		{AuthzEvent{Table: "grants", Principal: 7}, 2},
		{AuthzEvent{Table: "team_members", Principal: 8}, 1},
		{AuthzEvent{Table: "credentials", Credential: 70}, 2},
		{AuthzEvent{Table: "repos", Repo: 1}, 2},
		{AuthzEvent{Table: "grants", Team: 3}, 3},
		{AuthzEvent{Table: "org_members", Principal: 7}, 0},
		{ParseAuthzEvent("garbage"), 3},
		{ParseAuthzEvent(`{"t":"principals","p":8}`), 1},
	} {
		warm()
		before := s.roles
		z.Invalidate(tc.ev)
		warm()
		if got := s.roles - before; got != tc.reload {
			t.Errorf("%+v: %d roles reloaded, want %d", tc.ev, got, tc.reload)
		}
	}

	if _, err := a.SSHKey(ctx, []byte{1}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		ev     AuthzEvent
		reload bool
	}{
		{AuthzEvent{Table: "grants", Principal: 7}, false},
		{AuthzEvent{Table: "credentials", Credential: 71}, false},
		{AuthzEvent{Table: "credentials", Credential: 70}, true},
		{AuthzEvent{Table: "principals", Principal: 7}, true},
		{AuthzEvent{Table: "ssh_revocations"}, true},
	} {
		before := s.creds
		a.Invalidate(tc.ev)
		if _, err := a.SSHKey(ctx, []byte{1}); err != nil {
			t.Fatal(err)
		}
		if got := s.creds > before; got != tc.reload {
			t.Errorf("%+v: reloaded %v", tc.ev, got)
		}
	}
}
