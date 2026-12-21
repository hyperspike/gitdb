package reconciler

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/hyperspike/gitdb/internal/keys"
	"github.com/hyperspike/gitdb/internal/objstore"
	"github.com/hyperspike/gitdb/internal/transport"
)

// Erasure steps, in order (design §11.10). Each one's completion time is recorded in
// org_erasures; a step is redone until it succeeds, and every step is idempotent.
const (
	StepReplicas = "replicas_purged"
	StepPools    = "pools_released"
	StepBackups  = "backups_dropped"
	StepKEK      = "kek_destroyed"
)

// Erasure is an org whose erasure was requested and isn't complete. Done holds the steps
// already finished.
type Erasure struct {
	Org         int64
	RequestedAt time.Time
	Done        map[string]bool
}

// ErasureReplica is one replica of an erased org's repo on a node that isn't dead.
type ErasureReplica struct {
	Repo transport.RepoID
	Node transport.NodeID
}

// ErasurePool is a pool one of the erased org's repos belonged to: Members are its live
// members (other orgs' forks) and Nodes the live nodes holding it.
type ErasurePool struct {
	Pool         int64
	ObjectFormat string
	Members      []transport.RepoID
	Nodes        []transport.NodeID
}

// ErasureStore is the erasure loop's view of PostgreSQL.
type ErasureStore interface {
	PendingErasures(ctx context.Context) ([]Erasure, error)
	ErasureReplicas(ctx context.Context, org int64) ([]ErasureReplica, error)
	// DropReplicas deletes every replicas row of the org's repos, dead nodes' included.
	DropReplicas(ctx context.Context, org int64) error
	ErasurePools(ctx context.Context, org int64) ([]ErasurePool, error)
	// DropPool forgets a pool no live repo uses: its pool_replicas rows.
	DropPool(ctx context.Context, pool int64) error
	// ErasureRepos lists every repo the org had.
	ErasureRepos(ctx context.Context, org int64) ([]transport.RepoID, error)
	// DropBackups deletes the org's backups, backup_jobs and restore_jobs rows.
	DropBackups(ctx context.Context, org int64) error
	// MarkKEKDestroyed sets org_keks.destroyed_at.
	MarkKEKDestroyed(ctx context.Context, org int64, now time.Time) error
	MarkErasure(ctx context.Context, org int64, step string, now time.Time) error
	FailErasure(ctx context.Context, org int64, err error) error
	FinishErasure(ctx context.Context, org int64) error
	// DeletedReplicas claims for purging the repos deleted outside an org erasure for grace,
	// or marked to purge now, and returns up to limit replicas, on nodes that aren't dead, of
	// the claimed repos. A claimed repo can no longer be restored. DropReplica forgets one
	// (dead nodes' rows go with it).
	// now is the reconciler's clock, as for backups.
	DeletedReplicas(ctx context.Context, now time.Time, grace time.Duration, limit int) ([]ErasureReplica, error)
	DropReplica(ctx context.Context, r ErasureReplica) error
}

// Erasures carries out requested org erasures (`gitdb-admin org erase`): it deletes the org's
// repos on every replica, releases or deletes their pools, deletes their backups and destroys
// the org's KEK, which makes any bundle that survives (object lock, versioning) unreadable.
func (r *Reconciler) Erasures(ctx context.Context) error {
	pending, err := r.cfg.Store.PendingErasures(ctx)
	if err != nil {
		return err
	}
	var errs []error
	for _, e := range pending {
		if err := r.erase(ctx, e); err != nil {
			r.m.erasures.WithLabelValues("error").Inc()
			r.cfg.Log.WarnContext(ctx, "org erasure step failed", "org", e.Org, "err", err)
			errs = append(errs, err)
			if ferr := r.cfg.Store.FailErasure(ctx, e.Org, err); ferr != nil {
				return ferr
			}
			continue
		}
		r.m.erasures.WithLabelValues("ok").Inc()
		r.cfg.Log.InfoContext(ctx, "org erased", "org", e.Org, "took", r.cfg.Clock.Since(e.RequestedAt))
	}
	return errors.Join(errs...)
}

func (r *Reconciler) erase(ctx context.Context, e Erasure) error {
	steps := []struct {
		name string
		run  func(context.Context, int64) error
	}{
		{StepReplicas, r.purgeReplicas},
		{StepPools, r.releasePools},
		{StepBackups, r.dropBackups},
		{StepKEK, r.destroyKEK},
	}
	for _, s := range steps {
		if e.Done[s.name] {
			continue
		}
		if err := s.run(ctx, e.Org); err != nil {
			return fmt.Errorf("%s: %w", s.name, err)
		}
		if err := r.cfg.Store.MarkErasure(ctx, e.Org, s.name, r.cfg.Clock.Now()); err != nil {
			return err
		}
	}
	return r.cfg.Store.FinishErasure(ctx, e.Org)
}

// purgeReplicas deletes the repos' data on every node that isn't dead. A dead node's disk is
// gone or will be wiped before it serves again (M2.L1); its rows go with the rest.
func (r *Reconciler) purgeReplicas(ctx context.Context, org int64) error {
	replicas, err := r.cfg.Store.ErasureReplicas(ctx, org)
	if err != nil {
		return err
	}
	var errs []error
	for _, rp := range replicas {
		cl, err := r.cfg.Nodes.Get(rp.Node)
		if err == nil {
			err = cl.DeleteRepo(ctx, rp.Repo)
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("repo %d on %s: %w", rp.Repo, rp.Node, err))
		}
	}
	if err := errors.Join(errs...); err != nil {
		return err
	}
	return r.cfg.Store.DropReplicas(ctx, org)
}

// releasePools deletes the pools only the org used. A pool shared with another org's forks
// syncs without the erased members and repacks, so their refs go at once and the objects
// only they reached go after prune_grace; objects the forks reach stay, as with any fork.
func (r *Reconciler) releasePools(ctx context.Context, org int64) error {
	pools, err := r.cfg.Store.ErasurePools(ctx, org)
	if err != nil {
		return err
	}
	var errs []error
	for _, p := range pools {
		var perr []error
		for _, id := range p.Nodes {
			cl, err := r.cfg.Nodes.Get(id)
			if err == nil {
				if len(p.Members) == 0 {
					err = cl.DeletePool(ctx, p.Pool)
				} else {
					_, err = cl.SyncPool(ctx, transport.PoolSync{Pool: p.Pool, ObjectFormat: p.ObjectFormat, Members: p.Members, Repack: true})
				}
			}
			if err != nil {
				perr = append(perr, fmt.Errorf("pool %d on %s: %w", p.Pool, id, err))
			}
		}
		if len(perr) == 0 && len(p.Members) == 0 {
			if err := r.cfg.Store.DropPool(ctx, p.Pool); err != nil {
				perr = append(perr, err)
			}
		}
		errs = append(errs, perr...)
	}
	return errors.Join(errs...)
}

// dropBackups deletes every object under the org's repos' prefixes, then the rows. Under
// object lock a delete only hides the version until retention ends; the KEK's destruction
// is what makes those unreadable.
func (r *Reconciler) dropBackups(ctx context.Context, org int64) error {
	if r.cfg.Objects != nil {
		repos, err := r.cfg.Store.ErasureRepos(ctx, org)
		if err != nil {
			return err
		}
		for _, repo := range repos {
			objs, err := r.cfg.Objects.List(ctx, fmt.Sprintf("repos/%d/", repo))
			if err != nil {
				return err
			}
			for _, k := range objs {
				if err := r.cfg.Objects.Delete(ctx, k); err != nil && !errors.Is(err, objstore.ErrNotFound) {
					return fmt.Errorf("delete %s: %w", k, err)
				}
			}
		}
	}
	return r.cfg.Store.DropBackups(ctx, org)
}

// destroyKEK deletes every version of the org's KEK.
func (r *Reconciler) destroyKEK(ctx context.Context, org int64) error {
	if r.cfg.OrgKEKs != nil {
		if err := r.cfg.OrgKEKs.Destroy(ctx, org); err != nil && !errors.Is(err, keys.ErrNoKEK) {
			return err
		}
	}
	return r.cfg.Store.MarkKEKDestroyed(ctx, org, r.cfg.Clock.Now())
}

// PurgeDeleted removes the data of deleted repos from their nodes once delete_grace has passed
// (`admin_delete_repo` leaves the row for audit; the bytes go here), then their replicas rows.
func (r *Reconciler) PurgeDeleted(ctx context.Context) error {
	for ctx.Err() == nil {
		replicas, err := r.cfg.Store.DeletedReplicas(ctx, r.cfg.Clock.Now(), r.cfg.DeleteGrace, 100)
		if err != nil || len(replicas) == 0 {
			return err
		}
		var errs []error
		for _, rp := range replicas {
			cl, err := r.cfg.Nodes.Get(rp.Node)
			if err == nil {
				err = cl.DeleteRepo(ctx, rp.Repo)
			}
			if err == nil {
				err = r.cfg.Store.DropReplica(ctx, rp)
			}
			if err != nil {
				errs = append(errs, fmt.Errorf("repo %d on %s: %w", rp.Repo, rp.Node, err))
			}
		}
		if err := errors.Join(errs...); err != nil {
			return err // the next pass retries; don't spin on an unreachable node
		}
	}
	return ctx.Err()
}
