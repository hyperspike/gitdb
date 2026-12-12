package reconciler

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/hyperspike/gitdb/internal/transport"
)

// MaintJob is one replica's weekly cruft repack and prune (design §8.1).
type MaintJob struct {
	Repo transport.RepoID
	Node transport.NodeID
}

// MaintStore is the maintenance loop's part of Store.
type MaintStore interface {
	// ClaimMaintenance leases up to limit replicas due for their weekly maintenance: healthy,
	// current (applied_generation = generation), on live nodes, last maintained before
	// now-every, at most one per repo, and none of a repo whose other replica holds a lease
	// younger than lease.
	ClaimMaintenance(ctx context.Context, now time.Time, every, lease, alive time.Duration, limit int) ([]MaintJob, error)
	// FinishMaintenance records a successful run at now and releases the lease. A failed run
	// keeps its lease, so it is retried once the lease expires.
	FinishMaintenance(ctx context.Context, job MaintJob, now time.Time) error
}

const (
	defaultMaintEvery   = 7 * 24 * time.Hour
	defaultMaintTimeout = 2 * time.Hour
	maintBatch          = 4
)

// Maintain runs the weekly cruft repack and prune on the replicas that are due, staggering
// each repo's replicas so at most one is doing a heavy repack at a time (M3.M1).
func (r *Reconciler) Maintain(ctx context.Context) error {
	every, timeout := r.cfg.MaintenanceEvery, r.cfg.MaintenanceTimeout
	if every <= 0 {
		every = defaultMaintEvery
	}
	if timeout <= 0 {
		timeout = defaultMaintTimeout
	}
	jobs, err := r.cfg.Store.ClaimMaintenance(ctx, r.cfg.Clock.Now(), every, timeout, r.cfg.HeartbeatTTL, maintBatch)
	if err != nil {
		return fmt.Errorf("claim maintenance: %w", err)
	}
	var (
		wg       sync.WaitGroup
		mu       sync.Mutex
		firstErr error
	)
	for _, j := range jobs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := r.maintain(ctx, j, timeout); err != nil {
				mu.Lock()
				if firstErr == nil {
					firstErr = err
				}
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	return firstErr
}

func (r *Reconciler) maintain(ctx context.Context, j MaintJob, timeout time.Duration) error {
	cl, err := r.cfg.Nodes.Get(j.Node)
	if err == nil {
		mctx, cancel := context.WithTimeout(ctx, timeout)
		err = cl.RunMaintenance(mctx, j.Repo, transport.MaintPrune, 0)
		cancel()
	}
	if err != nil {
		r.m.maint.WithLabelValues("error").Inc()
		r.cfg.Log.WarnContext(ctx, "weekly maintenance failed; retried when the lease expires", "repo", int64(j.Repo), "node", j.Node, "err", err)
		return nil
	}
	r.m.maint.WithLabelValues("ok").Inc()
	r.cfg.Log.InfoContext(ctx, "weekly maintenance", "repo", int64(j.Repo), "node", j.Node)
	return r.cfg.Store.FinishMaintenance(ctx, j, r.cfg.Clock.Now())
}
