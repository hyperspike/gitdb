package faulty

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"go.uber.org/goleak"

	"github.com/hyperspike/gitdb/internal/transport"
)

func TestMain(m *testing.M) { goleak.VerifyTestMain(m) }

// recorder is an inner client that records Apply generations in arrival order.
type recorder struct {
	transport.NodeClient
	mu   sync.Mutex
	gens []transport.Generation
}

func (r *recorder) ID() transport.NodeID { return "n1" }
func (r *recorder) Close() error         { return nil }
func (r *recorder) Apply(_ context.Context, _ transport.RepoID, g transport.Generation) (transport.Generation, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.gens = append(r.gens, g)
	return g, nil
}
func (r *recorder) Promote(context.Context, transport.RepoID, transport.TxID) error { return nil }

func (r *recorder) seen() []transport.Generation {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]transport.Generation(nil), r.gens...)
}

func ctx(t *testing.T) context.Context {
	c, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	return c
}

func TestDropAndPartition(t *testing.T) {
	f, r := New(), &recorder{}
	c := f.Wrap(r)
	f.Set("n1", Apply, Rule{Drop: true})
	if _, err := c.Apply(ctx(t), 1, 1); !errors.Is(err, transport.ErrUnavailable) {
		t.Fatalf("dropped Apply: %v", err)
	}
	if err := c.Promote(ctx(t), 1, transport.TxID{}); err != nil {
		t.Fatalf("Promote isn't targeted: %v", err)
	}
	f.Partition("n1")
	if err := c.Promote(ctx(t), 1, transport.TxID{}); !errors.Is(err, transport.ErrUnavailable) {
		t.Fatalf("partitioned: %v", err)
	}
	f.Heal("n1")
	if _, err := c.Apply(ctx(t), 1, 2); err != nil {
		t.Fatalf("healed: %v", err)
	}
	if got := r.seen(); len(got) != 1 || got[0] != 2 {
		t.Fatalf("inner saw %v, want only [2]", got)
	}
}

func TestDelay(t *testing.T) {
	f := New()
	c := f.Wrap(&recorder{})
	f.Set("n1", Any, Rule{Delay: 50 * time.Millisecond})
	start := time.Now()
	if _, err := c.Apply(ctx(t), 1, 1); err != nil || time.Since(start) < 50*time.Millisecond {
		t.Fatalf("delay: %v after %v", err, time.Since(start))
	}
	short, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()
	if _, err := c.Apply(short, 1, 1); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("delay past deadline: %v", err)
	}
}

func TestDuplicate(t *testing.T) {
	f, r := New(), &recorder{}
	f.Set("n1", Apply, Rule{Duplicate: true})
	if g, err := f.Wrap(r).Apply(ctx(t), 1, 4); err != nil || g != 4 {
		t.Fatalf("apply: %d, %v", g, err)
	}
	if got := r.seen(); len(got) != 2 {
		t.Fatalf("inner saw %v, want the call twice", got)
	}
}

// Held calls are released in a chosen order, each finishing before the next starts.
func TestHoldAndReorder(t *testing.T) {
	f, r := New(), &recorder{}
	c := f.Wrap(r)
	f.Set("n1", Apply, Rule{Hold: true})
	var wg sync.WaitGroup
	for g := range 3 {
		if err := waitHeldAfter(t, f, g, func() {
			wg.Go(func() { _, _ = c.Apply(ctx(t), 1, transport.Generation(g+1)) })
		}); err != nil {
			t.Fatal(err)
		}
	}
	if got := r.seen(); len(got) != 0 {
		t.Fatalf("held calls reached the node: %v", got)
	}
	if err := f.Release("n1", Apply, 2, 0); err != nil {
		t.Fatal(err)
	}
	if got := r.seen(); len(got) != 2 || got[0] != 3 || got[1] != 1 {
		t.Fatalf("after release(2,0) inner saw %v, want [3 1]", got)
	}
	if err := f.Release("n1", Apply); err != nil { // the rest, in arrival order
		t.Fatal(err)
	}
	wg.Wait()
	if got := r.seen(); len(got) != 3 || got[2] != 2 {
		t.Fatalf("inner saw %v, want [3 1 2]", got)
	}
	if err := f.Release("n1", Apply, 0); err == nil {
		t.Fatal("released a call that isn't held")
	}
}

// waitHeldAfter starts a call and waits until it is the (n+1)th held, so arrival order is
// deterministic.
func waitHeldAfter(t *testing.T, f *Faults, n int, start func()) error {
	start()
	return f.WaitHeld(ctx(t), "n1", Apply, n+1)
}

func TestHeldCallHonoursContext(t *testing.T) {
	f := New()
	c := f.Wrap(&recorder{})
	f.Set("n1", Apply, Rule{Hold: true})
	cx, cancel := context.WithCancel(context.Background())
	errc := make(chan error, 1)
	go func() { _, err := c.Apply(cx, 1, 1); errc <- err }()
	if err := f.WaitHeld(ctx(t), "n1", Apply, 1); err != nil {
		t.Fatal(err)
	}
	cancel()
	if err := <-errc; !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if err := f.WaitHeld(ctx(t), "n1", Apply, 0); err != nil {
		t.Fatal(err)
	}
}

// Rules change while calls run; Reset frees held calls.
func TestResetReleases(t *testing.T) {
	f, r := New(), &recorder{}
	c := f.Wrap(r)
	f.Set("n1", Apply, Rule{Hold: true})
	done := make(chan struct{})
	go func() { _, _ = c.Apply(ctx(t), 1, 9); close(done) }()
	if err := f.WaitHeld(ctx(t), "n1", Apply, 1); err != nil {
		t.Fatal(err)
	}
	f.Reset()
	<-done
	if got := r.seen(); len(got) != 1 || got[0] != 9 {
		t.Fatalf("inner saw %v", got)
	}
	if _, err := c.Apply(ctx(t), 1, 10); err != nil {
		t.Fatalf("after reset: %v", err)
	}
}
