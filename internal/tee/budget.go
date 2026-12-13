package tee

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"time"

	"golang.org/x/sync/semaphore"
)

// ErrAdmission means a new push waited admission_wait for its first chunk of budget and got
// none. The router rejects the push with a retryable error (design §5.1 step 3).
var ErrAdmission = errors.New("tee: buffer budget exhausted (retry later)")

// Budget is the router-wide tee buffer budget (tee_buffer_budget). Each chunk holds its size
// from before it is read from the client socket until the last replica has sent it, counted
// once however many replicas it goes to. When the budget is exhausted the router stops reading
// and TCP backpressure slows the clients. Waiters are served first come, first served.
type Budget struct {
	sem   *semaphore.Weighted
	total int64
	inUse atomic.Int64
	// Admission: pushes admitted and rejected, and the time admitted pushes waited.
	admitted, rejected, waited atomic.Int64
}

// Admissions reports pushes admitted and rejected so far and the total time admitted pushes
// waited for their first chunk, for the admission metrics (design §13).
func (b *Budget) Admissions() (admitted, rejected int64, waited time.Duration) {
	return b.admitted.Load(), b.rejected.Load(), time.Duration(b.waited.Load())
}

// NewBudget returns a budget of total bytes.
func NewBudget(total int64) *Budget {
	return &Budget{sem: semaphore.NewWeighted(total), total: total}
}

// Total returns the budget's size.
func (b *Budget) Total() int64 { return b.total }

// InUse returns the bytes currently held.
func (b *Budget) InUse() int64 { return b.inUse.Load() }

// Acquire blocks until n bytes are available or ctx ends.
func (b *Budget) Acquire(ctx context.Context, n int64) error {
	if n > b.total {
		return fmt.Errorf("tee: chunk of %d bytes exceeds the whole budget (%d)", n, b.total)
	}
	if err := b.sem.Acquire(ctx, n); err != nil {
		return err
	}
	b.inUse.Add(n)
	return nil
}

// AcquireFirst is Acquire for a push's first chunk: it gives up after wait with ErrAdmission,
// so a new push fails fast instead of queueing without bound.
func (b *Budget) AcquireFirst(ctx context.Context, n int64, wait time.Duration) error {
	wctx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	start := time.Now()
	err := b.Acquire(wctx, n)
	if err != nil && ctx.Err() == nil && errors.Is(err, context.DeadlineExceeded) {
		b.rejected.Add(1)
		return ErrAdmission
	}
	if err == nil {
		b.admitted.Add(1)
		b.waited.Add(int64(time.Since(start)))
	}
	return err
}

// Release returns n bytes.
func (b *Budget) Release(n int64) {
	b.inUse.Add(-n)
	b.sem.Release(n)
}
