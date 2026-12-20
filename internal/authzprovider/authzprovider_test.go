package authzprovider

import (
	"context"
	"errors"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jonboulle/clockwork"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/test/bufconn"

	authzv1 "github.com/hyperspike/gitdb/internal/gen/gitdb/authz/v1"
)

type fixture struct {
	srv   *Server
	g     *grpc.Server
	c     *Client
	clock *clockwork.FakeClock
	calls atomic.Int64
	allow atomic.Bool
}

func newFixture(t *testing.T, ttl time.Duration) *fixture {
	f := &fixture{clock: clockwork.NewFakeClock()}
	f.allow.Store(true)
	lis := bufconn.Listen(1 << 20)
	f.g = grpc.NewServer()
	f.srv = Register(f.g, HandlerFunc(func(_ context.Context, r Request) (Decision, time.Duration, error) {
		f.calls.Add(1)
		if r.Op == ForcePush {
			return Decision{Reason: "protected"}, ttl, nil
		}
		return Decision{Allow: f.allow.Load()}, ttl, nil
	}))
	go func() { _ = f.g.Serve(lis) }()
	t.Cleanup(f.g.Stop)
	conn, err := grpc.NewClient("passthrough:///bufnet", grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return lis.DialContext(ctx) }))
	if err != nil {
		t.Fatal(err)
	}
	f.c = New(conn, Options{Clock: f.clock, MaxTTL: time.Minute, Timeout: time.Second})
	t.Cleanup(func() { _ = f.c.Close() })
	return f
}

var req = Request{Principal: 1, Org: 2, Repo: 3, Op: Write, Ref: "refs/heads/main"}

func TestCacheAndFailClosed(t *testing.T) {
	f := newFixture(t, time.Hour) // capped at MaxTTL, a minute
	ctx := context.Background()
	for range 3 {
		d, err := f.c.Check(ctx, req)
		if err != nil || !d.Allow {
			t.Fatalf("Check = %v, %v", d, err)
		}
	}
	if f.calls.Load() != 1 {
		t.Fatalf("provider called %d times, want 1 (cached)", f.calls.Load())
	}
	d, err := f.c.Check(ctx, Request{Principal: 1, Org: 2, Repo: 3, Op: ForcePush, Ref: "refs/heads/main"})
	if err != nil || d.Allow || d.Reason != "protected" {
		t.Fatalf("force push = %v, %v", d, err)
	}

	// The provider goes away: the cached answer holds until the capped TTL, then fails closed.
	f.g.Stop()
	f.clock.Advance(59 * time.Second)
	if d, err := f.c.Check(ctx, req); err != nil || !d.Allow {
		t.Fatalf("cached while down = %v, %v", d, err)
	}
	if _, err := f.c.Fresh(ctx, req); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("Fresh while down = %v", err)
	}
	f.clock.Advance(2 * time.Second)
	if _, err := f.c.Check(ctx, req); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("expired while down = %v, want ErrUnavailable", err)
	}
}

func TestNoTTLNoCache(t *testing.T) {
	f := newFixture(t, 0)
	for range 2 {
		if _, err := f.c.Check(context.Background(), req); err != nil {
			t.Fatal(err)
		}
	}
	if f.calls.Load() != 2 {
		t.Fatalf("provider called %d times, want 2", f.calls.Load())
	}
}

func TestWatchInvalidates(t *testing.T) {
	f := newFixture(t, time.Hour)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go f.c.Watch(ctx)
	deadline := time.Now().Add(5 * time.Second)
	for f.srv.Watchers() == 0 {
		if time.Now().After(deadline) {
			t.Fatal("router never watched")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if _, err := f.c.Check(ctx, req); err != nil {
		t.Fatal(err)
	}
	other := Request{Principal: 9, Org: 2, Repo: 4, Op: Read}
	if _, err := f.c.Check(ctx, other); err != nil {
		t.Fatal(err)
	}
	f.allow.Store(false) // alice loses access; the forge says so
	f.srv.Invalidate(&authzv1.Invalidation{PrincipalIds: []int64{1}})
	for {
		d, err := f.c.Check(ctx, req)
		if err != nil {
			t.Fatal(err)
		}
		if !d.Allow {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("invalidation never applied")
		}
		time.Sleep(5 * time.Millisecond)
	}
	before := f.calls.Load()
	if _, err := f.c.Check(ctx, other); err != nil || f.calls.Load() != before {
		t.Fatalf("an unrelated answer was dropped (%d calls, was %d): %v", f.calls.Load(), before, err)
	}
}
