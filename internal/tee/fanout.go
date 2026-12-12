package tee

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"sync"
	"sync/atomic"
	"time"

	"github.com/hyperspike/gitdb/internal/transport"
)

// ErrQuorumLost means fewer than the write quorum of replicas remained during the tee. The
// router rejects the push with a retryable error (design §5.1 step 3).
var ErrQuorumLost = errors.New("tee: fewer than quorum replicas remain")

// ErrStalled is returned when a push in flight waits longer than tee_drop_after for budget.
// Pushes queued on a busy node (behind prepare_workers_per_disk) hold budget that the pushes
// the node is running need; giving up breaks that cycle. The client may retry.
var ErrStalled = errors.New("tee: stalled waiting for buffer budget (retry later)")

// Config sizes a Tee (design §13).
type Config struct {
	ChunkSize     int           // bulk_chunk_size
	ReplicaBuffer int64         // tee_replica_buffer, bytes
	DropAfter     time.Duration // tee_drop_after
	AdmissionWait time.Duration // admission_wait
}

// Tee fans pushes out to replicas. One Tee serves every push on a router and shares its
// budget.
type Tee struct {
	cfg    Config
	budget *Budget
	pool   *Pool
	slots  int // per-replica queue length, in chunks
}

// New returns a Tee drawing on budget.
func New(cfg Config, budget *Budget) (*Tee, error) {
	switch {
	case cfg.ChunkSize <= 0 || int64(cfg.ChunkSize) > cfg.ReplicaBuffer:
		return nil, fmt.Errorf("tee: chunk size %d must be positive and at most the replica buffer (%d)", cfg.ChunkSize, cfg.ReplicaBuffer)
	case cfg.ReplicaBuffer > budget.Total():
		return nil, fmt.Errorf("tee: replica buffer %d exceeds the budget %d", cfg.ReplicaBuffer, budget.Total())
	case cfg.DropAfter <= 0 || cfg.AdmissionWait <= 0:
		return nil, errors.New("tee: drop_after and admission_wait must be positive")
	}
	return &Tee{cfg: cfg, budget: budget, pool: NewPool(cfg.ChunkSize, budget), slots: int(cfg.ReplicaBuffer / int64(cfg.ChunkSize))}, nil
}

// Pool returns the Tee's chunk pool, for metrics and tests.
func (t *Tee) Pool() *Pool { return t.pool }

// Budget returns the buffer budget the Tee draws from.
func (t *Tee) Budget() *Budget { return t.budget }

// Replica is one destination of a push.
type Replica struct {
	ID transport.NodeID
	W  transport.PackWriter
}

// ReplicaResult is what happened to one replica.
type ReplicaResult struct {
	ID       transport.NodeID
	Prepared transport.Prepared
	// Err is set when the replica failed, was dropped, or reported a hash or size that
	// doesn't match what the router read.
	Err     error
	Dropped bool
}

// OK reports whether the replica prepared the pack the router read.
func (r ReplicaResult) OK() bool { return r.Err == nil }

// Result is the outcome of a tee.
type Result struct {
	SHA256   []byte
	Size     int64
	Replicas []ReplicaResult
	// Prepared counts replicas that replied PREPARED with a matching hash and size.
	Prepared int
}

// replica is the tee's state for one destination.
type replica struct {
	id      transport.NodeID
	w       transport.PackWriter
	q       chan *Chunk
	done    chan struct{}
	failed  atomic.Bool
	sendErr error // written by the sender before done closes
	dropped bool
	res     ReplicaResult
}

func (r *replica) send() {
	defer close(r.done)
	for c := range r.q {
		if r.sendErr == nil && !r.failed.Load() {
			if err := r.w.WriteChunk(c); err != nil {
				r.sendErr = err
				r.failed.Store(true)
			}
		}
		c.Release()
	}
}

// offer queues c for the replica, waiting at most d while its queue is full.
func (r *replica) offer(ctx context.Context, c *Chunk, timer *time.Timer, d time.Duration) (bool, error) {
	select {
	case r.q <- c:
		return true, nil
	default:
	}
	timer.Reset(d)
	defer timer.Stop()
	for {
		select {
		case r.q <- c:
			return true, nil
		case <-timer.C:
			return false, nil
		case <-ctx.Done():
			return false, ctx.Err()
		}
	}
}

// Run reads src to EOF, hashing it, and streams it to every replica. Fewer than quorum
// replicas left at any point aborts the push with ErrQuorumLost. On any error every remaining
// writer is aborted and every chunk returned. On success the caller gets each replica's
// verdict; Result.Prepared >= quorum means the pack is prepared on a quorum.
func (t *Tee) Run(ctx context.Context, src io.Reader, replicas []Replica, quorum int) (Result, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	rs := make([]*replica, len(replicas))
	for i, r := range replicas {
		rs[i] = &replica{id: r.ID, w: r.W, q: make(chan *Chunk, t.slots), done: make(chan struct{})}
		rs[i].res.ID = r.ID
		go rs[i].send()
	}
	live := len(rs)
	stopAll := func() {
		for _, r := range rs {
			if !r.dropped {
				r.w.Abort()
				close(r.q)
				r.dropped = true
			}
		}
		for _, r := range rs {
			<-r.done
		}
	}
	// drop removes a replica from the push. A replica whose sender failed is dropped with the
	// sender's error, read once the sender has drained its queue and exited.
	drop := func(r *replica, why error) {
		r.dropped, r.res.Dropped = true, true
		r.w.Abort()
		close(r.q)
		live--
		if why == nil {
			<-r.done
			why = fmt.Errorf("send: %w", r.sendErr)
		}
		r.res.Err = why
	}
	if live < quorum {
		stopAll()
		return Result{}, ErrQuorumLost
	}

	h := sha256.New()
	var size int64
	timer := time.NewTimer(time.Hour)
	timer.Stop()
	first := true
	for {
		var err error
		if first {
			err = t.budget.AcquireFirst(ctx, int64(t.cfg.ChunkSize), t.cfg.AdmissionWait)
			first = false
		} else if err = t.budget.AcquireFirst(ctx, int64(t.cfg.ChunkSize), t.cfg.DropAfter); errors.Is(err, ErrAdmission) {
			err = ErrStalled
		}
		if err != nil {
			stopAll()
			return Result{}, err
		}
		c := t.pool.get()
		n, rerr := io.ReadFull(src, c.b)
		if n == 0 {
			c.Release()
		} else {
			c.b = c.b[:n]
			h.Write(c.b)
			size += int64(n)
			for _, r := range rs {
				if r.dropped {
					continue
				}
				if r.failed.Load() {
					drop(r, nil)
					continue
				}
				c.Retain()
				ok, oerr := r.offer(ctx, c, timer, t.cfg.DropAfter)
				if oerr != nil {
					c.Release()
					c.Release()
					stopAll()
					return Result{}, oerr
				}
				if !ok {
					c.Release()
					if r.failed.Load() {
						drop(r, nil)
					} else {
						drop(r, fmt.Errorf("tee: replica buffer full for %v", t.cfg.DropAfter))
					}
				}
			}
			c.Release()
		}
		if errors.Is(rerr, io.EOF) || errors.Is(rerr, io.ErrUnexpectedEOF) {
			break
		}
		if rerr != nil {
			stopAll()
			return Result{}, fmt.Errorf("tee: read: %w", rerr)
		}
		if live < quorum {
			stopAll()
			return Result{}, ErrQuorumLost
		}
	}

	// Close the streams and collect verdicts in parallel.
	sum := h.Sum(nil)
	var wg sync.WaitGroup
	for _, r := range rs {
		if r.dropped {
			<-r.done
			continue
		}
		close(r.q)
		wg.Go(func() {
			<-r.done
			if r.sendErr != nil {
				r.w.Abort()
				r.res.Err = fmt.Errorf("send: %w", r.sendErr)
				return
			}
			p, err := r.w.CloseAndVerify()
			r.res.Prepared = p
			switch {
			case err != nil:
				r.res.Err = err
			case p.Size != size || !bytes.Equal(p.SHA256, sum):
				r.res.Err = fmt.Errorf("tee: replica %s prepared %d bytes with a different hash (router read %d)", r.id, p.Size, size)
			}
		})
	}
	wg.Wait()
	res := Result{SHA256: sum, Size: size}
	for _, r := range rs {
		res.Replicas = append(res.Replicas, r.res)
		if r.res.OK() {
			res.Prepared++
		}
	}
	if res.Prepared < quorum {
		return res, ErrQuorumLost
	}
	return res, nil
}
