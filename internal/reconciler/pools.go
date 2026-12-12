package reconciler

import (
	"context"
	"fmt"
	"time"

	"github.com/hyperspike/gitdb/internal/transport"
)

// PoolJob is one pool replica's sync (design §8.2).
type PoolJob struct {
	Pool         int64
	Node         transport.NodeID
	ObjectFormat string
	// Members are the network's live repos.
	Members []transport.RepoID
	// Repack is due: the weekly cruft repack and prune follows the sync.
	Repack bool
}

// PoolStore is the pool-sync loop's part of Store.
type PoolStore interface {
	// DuePoolSyncs returns up to limit pool replicas on live nodes last synced before
	// now-every, with Repack set for those last repacked before now-weekly.
	DuePoolSyncs(ctx context.Context, now time.Time, every, weekly, alive time.Duration, limit int) ([]PoolJob, error)
	// FinishPoolSync records a sync (and a repack) at now.
	FinishPoolSync(ctx context.Context, job PoolJob, now time.Time) error
}

const (
	defaultPoolSyncEvery = 10 * time.Minute
	poolBatch            = 8
)

// SyncPools has each pool replica fetch its network's members' refs, so the pool's refs cover
// everything any member reaches and its weekly repack is safe. Jobs run one at a time, so a
// pool never has two replicas repacking at once.
func (r *Reconciler) SyncPools(ctx context.Context) error {
	every, weekly := r.cfg.PoolSyncEvery, r.cfg.MaintenanceEvery
	if every <= 0 {
		every = defaultPoolSyncEvery
	}
	if weekly <= 0 {
		weekly = defaultMaintEvery
	}
	timeout := r.cfg.MaintenanceTimeout
	if timeout <= 0 {
		timeout = defaultMaintTimeout
	}
	jobs, err := r.cfg.Store.DuePoolSyncs(ctx, r.cfg.Clock.Now(), every, weekly, r.cfg.HeartbeatTTL, poolBatch)
	if err != nil {
		return fmt.Errorf("due pool syncs: %w", err)
	}
	for _, j := range jobs {
		cl, err := r.cfg.Nodes.Get(j.Node)
		var synced int
		if err == nil {
			pctx, cancel := context.WithTimeout(ctx, timeout)
			synced, err = cl.SyncPool(pctx, transport.PoolSync{Pool: j.Pool, ObjectFormat: j.ObjectFormat, Members: j.Members, Repack: j.Repack})
			cancel()
		}
		if err != nil {
			r.m.poolSyncs.WithLabelValues("error").Inc()
			r.cfg.Log.WarnContext(ctx, "pool sync failed", "pool", j.Pool, "node", j.Node, "err", err)
			continue
		}
		r.m.poolSyncs.WithLabelValues("ok").Inc()
		r.cfg.Log.DebugContext(ctx, "pool synced", "pool", j.Pool, "node", j.Node, "members", synced, "repack", j.Repack)
		if err := r.cfg.Store.FinishPoolSync(ctx, j, r.cfg.Clock.Now()); err != nil {
			return err
		}
	}
	return nil
}
