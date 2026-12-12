package tee

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"hash"
	"io"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.uber.org/goleak"

	"github.com/hyperspike/gitdb/internal/transport"
)

func TestMain(m *testing.M) { goleak.VerifyTestMain(m) }

const chunk = 64 << 10

// fakeWriter is a PackWriter that behaves like the gRPC one: WriteChunk takes a reference and
// releases it a moment later, as if the bytes were written by another goroutine.
type fakeWriter struct {
	mu        sync.Mutex
	h         hash.Hash
	n         int64
	stall     bool          // block every WriteChunk until aborted
	failAfter int           // fail WriteChunk after this many chunks (0 = never)
	corrupt   bool          // report a wrong hash
	aborted   chan struct{} // closed by Abort
	abortOnce sync.Once
	pending   sync.WaitGroup
}

func newFake() *fakeWriter { return &fakeWriter{h: sha256.New(), aborted: make(chan struct{})} }

func (w *fakeWriter) Write([]byte) (int, error) { return 0, errors.New("use WriteChunk") }

func (w *fakeWriter) WriteChunk(c transport.Chunk) error {
	if w.stall {
		<-w.aborted
		return errors.New("stream aborted")
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.failAfter > 0 && w.n >= int64(w.failAfter*chunk) {
		return errors.New("connection reset")
	}
	w.h.Write(c.Bytes())
	w.n += int64(len(c.Bytes()))
	c.Retain()
	w.pending.Go(func() { time.Sleep(time.Millisecond); c.Release() })
	return nil
}

func (w *fakeWriter) CloseAndVerify() (transport.Prepared, error) {
	w.pending.Wait()
	w.mu.Lock()
	defer w.mu.Unlock()
	sum := w.h.Sum(nil)
	if w.corrupt {
		sum[0] ^= 1
	}
	return transport.Prepared{SHA256: sum, Size: w.n}, nil
}

// Abort doesn't wait for in-flight releases: like gRPC, they finish asynchronously.
func (w *fakeWriter) Abort() { w.abortOnce.Do(func() { close(w.aborted) }) }

func newTee(t *testing.T, budgetChunks, replicaChunks int, dropAfter time.Duration) *Tee {
	t.Helper()
	tee, err := New(Config{
		ChunkSize: chunk, ReplicaBuffer: int64(replicaChunks * chunk),
		DropAfter: dropAfter, AdmissionWait: 100 * time.Millisecond,
	}, NewBudget(int64(budgetChunks*chunk)))
	if err != nil {
		t.Fatal(err)
	}
	return tee
}

func replicas(ws ...*fakeWriter) []Replica {
	out := make([]Replica, len(ws))
	for i, w := range ws {
		out[i] = Replica{ID: transport.NodeID(fmt.Sprintf("n%d", i+1)), W: w}
	}
	return out
}

func data(t *testing.T, n int) []byte {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return b
}

// After every push, every chunk is back in the pool and the budget is empty. Releases of
// aborted streams finish asynchronously, so allow them a moment.
func checkReturned(t *testing.T, tee *Tee) {
	t.Helper()
	for end := time.Now().Add(time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		if tee.Pool().Outstanding() == 0 && tee.budget.InUse() == 0 {
			return
		}
	}
	if n := tee.Pool().Outstanding(); n != 0 {
		t.Errorf("%d chunks not returned to the pool", n)
	}
	if n := tee.budget.InUse(); n != 0 {
		t.Errorf("%d bytes of budget still held", n)
	}
}

func TestTeeToThree(t *testing.T) {
	tee := newTee(t, 64, 8, time.Second)
	for _, size := range []int{0, 1, chunk, 10*chunk + 17} {
		in := data(t, size)
		ws := []*fakeWriter{newFake(), newFake(), newFake()}
		res, err := tee.Run(context.Background(), bytes.NewReader(in), replicas(ws...), 2)
		if err != nil {
			t.Fatalf("%d bytes: %v", size, err)
		}
		want := sha256.Sum256(in)
		if res.Prepared != 3 || res.Size != int64(size) || !bytes.Equal(res.SHA256, want[:]) {
			t.Fatalf("%d bytes: %+v", size, res)
		}
		checkReturned(t, tee)
	}
}

func TestSlowReplicaDropped(t *testing.T) {
	tee := newTee(t, 64, 4, 50*time.Millisecond)
	slow := newFake()
	slow.stall = true
	start := time.Now()
	res, err := tee.Run(context.Background(), bytes.NewReader(data(t, 20*chunk)), replicas(newFake(), slow, newFake()), 2)
	if err != nil {
		t.Fatal(err)
	}
	if res.Prepared != 2 || !res.Replicas[1].Dropped || res.Replicas[1].OK() {
		t.Fatalf("result: %+v", res.Replicas)
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("took %v: the slow replica stalled the push", d)
	}
	checkReturned(t, tee)
}

func TestQuorumLost(t *testing.T) {
	tee := newTee(t, 64, 4, 30*time.Millisecond)
	a, b := newFake(), newFake()
	a.stall, b.stall = true, true
	_, err := tee.Run(context.Background(), bytes.NewReader(data(t, 20*chunk)), replicas(newFake(), a, b), 2)
	if !errors.Is(err, ErrQuorumLost) {
		t.Fatalf("err = %v, want ErrQuorumLost", err)
	}
	checkReturned(t, tee)

	_, err = tee.Run(context.Background(), bytes.NewReader(nil), replicas(newFake()), 2)
	if !errors.Is(err, ErrQuorumLost) {
		t.Fatalf("too few replicas at start: %v", err)
	}
}

func TestFailingAndCorruptReplicas(t *testing.T) {
	tee := newTee(t, 64, 4, time.Second)
	failing, corrupt := newFake(), newFake()
	failing.failAfter = 2
	corrupt.corrupt = true
	res, err := tee.Run(context.Background(), bytes.NewReader(data(t, 12*chunk)), replicas(newFake(), failing, corrupt, newFake()), 2)
	if err != nil {
		t.Fatal(err)
	}
	if res.Prepared != 2 || res.Replicas[1].OK() || res.Replicas[2].OK() {
		t.Fatalf("result: %+v", res.Replicas)
	}
	checkReturned(t, tee)
}

// errReader fails after some bytes, like a client that disconnects.
type errReader struct {
	r   io.Reader
	n   int
	err error
}

func (e *errReader) Read(p []byte) (int, error) {
	if e.n <= 0 {
		return 0, e.err
	}
	if len(p) > e.n {
		p = p[:e.n]
	}
	n, err := e.r.Read(p)
	e.n -= n
	return n, err
}

func TestClientReadError(t *testing.T) {
	tee := newTee(t, 64, 4, time.Second)
	ws := []*fakeWriter{newFake(), newFake(), newFake()}
	src := &errReader{r: bytes.NewReader(data(t, 10*chunk)), n: 3*chunk + 5, err: errors.New("client went away")}
	if _, err := tee.Run(context.Background(), src, replicas(ws...), 2); err == nil {
		t.Fatal("read error swallowed")
	}
	for i, w := range ws {
		select {
		case <-w.aborted:
		default:
			t.Errorf("replica %d not aborted", i)
		}
	}
	checkReturned(t, tee)
}

// A cancelled push returns every chunk to the pool.
func TestCancelReturnsChunks(t *testing.T) {
	tee := newTee(t, 64, 4, time.Minute)
	slow := []*fakeWriter{newFake(), newFake(), newFake()}
	for _, w := range slow {
		w.stall = true
	}
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(50*time.Millisecond, cancel)
	_, err := tee.Run(ctx, bytes.NewReader(data(t, 40*chunk)), replicas(slow...), 2)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	checkReturned(t, tee)
}

// F25: router-wide budget accounting under concurrency. The budget bounds the bytes held
// across every push, however many replicas each has, and is fully returned afterwards.
func TestBudgetUnderConcurrency(t *testing.T) {
	const budgetChunks = 8
	tee := newTee(t, budgetChunks, 2, 5*time.Second)
	var peak atomic.Int64
	stop := make(chan struct{})
	sampled := make(chan struct{})
	go func() {
		defer close(sampled)
		for {
			select {
			case <-stop:
				return
			default:
			}
			if v := tee.budget.InUse(); v > peak.Load() {
				peak.Store(v)
			}
		}
	}()

	var wg sync.WaitGroup
	errs := make(chan error, 16)
	for range 16 {
		wg.Go(func() {
			in := data(t, 6*chunk+3)
			ws := []*fakeWriter{newFake(), newFake(), newFake()}
			// Admission may legitimately fail under this much contention; retry like a client.
			for {
				res, err := tee.Run(context.Background(), bytes.NewReader(in), replicas(ws...), 2)
				if errors.Is(err, ErrAdmission) {
					ws = []*fakeWriter{newFake(), newFake(), newFake()}
					continue
				}
				if err == nil && res.Prepared != 3 {
					err = fmt.Errorf("prepared %d", res.Prepared)
				}
				errs <- err
				return
			}
		})
	}
	wg.Wait()
	close(stop)
	<-sampled
	close(errs)
	for err := range errs {
		if err != nil {
			t.Error(err)
		}
	}
	if p := peak.Load(); p > budgetChunks*chunk {
		t.Errorf("peak budget use %d exceeds the budget %d", p, budgetChunks*chunk)
	}
	checkReturned(t, tee)
}

// A new push that can't get its first chunk of budget within admission_wait fails with the
// retryable ErrAdmission.
func TestAdmission(t *testing.T) {
	tee := newTee(t, 2, 2, time.Minute)
	if err := tee.budget.Acquire(context.Background(), 2*chunk); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	_, err := tee.Run(context.Background(), bytes.NewReader(data(t, chunk)), replicas(newFake(), newFake()), 2)
	if !errors.Is(err, ErrAdmission) {
		t.Fatalf("err = %v, want ErrAdmission", err)
	}
	if d := time.Since(start); d < 100*time.Millisecond || d > 2*time.Second {
		t.Fatalf("gave up after %v, want about admission_wait", d)
	}
	tee.budget.Release(2 * chunk)
	checkReturned(t, tee)
}

// A push in flight that can't get budget for tee_drop_after gives up with ErrStalled and
// returns everything it held, rather than waiting forever. Here the replicas never consume, as
// when a node queues the stream behind prepare_workers, so the push's own chunks hold the
// whole budget.
func TestStalledOnBudget(t *testing.T) {
	tee := newTee(t, 2, 2, 200*time.Millisecond)
	a, b := newFake(), newFake()
	a.stall, b.stall = true, true
	start := time.Now()
	_, err := tee.Run(context.Background(), bytes.NewReader(data(t, 4*chunk)), replicas(a, b), 2)
	if !errors.Is(err, ErrStalled) {
		t.Fatalf("err = %v, want ErrStalled", err)
	}
	if d := time.Since(start); d < 150*time.Millisecond || d > 3*time.Second {
		t.Fatalf("gave up after %v, want about tee_drop_after", d)
	}
	checkReturned(t, tee)
}

func TestConfigValidation(t *testing.T) {
	b := NewBudget(4 * chunk)
	for name, cfg := range map[string]Config{
		"chunk above replica buffer":  {ChunkSize: 2 * chunk, ReplicaBuffer: chunk, DropAfter: time.Second, AdmissionWait: time.Second},
		"replica buffer above budget": {ChunkSize: chunk, ReplicaBuffer: 8 * chunk, DropAfter: time.Second, AdmissionWait: time.Second},
		"zero drop":                   {ChunkSize: chunk, ReplicaBuffer: chunk, AdmissionWait: time.Second},
	} {
		if _, err := New(cfg, b); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}
