package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/hyperspike/gitdb/internal/reconciler"
	"github.com/hyperspike/gitdb/internal/transport"
)

// erasureColumns maps an erasure step to its org_erasures column; nothing else is ever
// formatted into SQL.
var erasureColumns = map[string]string{
	reconciler.StepReplicas: "replicas_purged_at",
	reconciler.StepPools:    "pools_released_at",
	reconciler.StepBackups:  "backups_dropped_at",
	reconciler.StepKEK:      "kek_destroyed_at",
}

// PendingErasures implements reconciler.ErasureStore.
func (s ReconcilerStore) PendingErasures(ctx context.Context) ([]reconciler.Erasure, error) {
	rows, err := s.Pool.Query(ctx, `SELECT org_id, requested_at, replicas_purged_at IS NOT NULL, pools_released_at IS NOT NULL,
		  backups_dropped_at IS NOT NULL, kek_destroyed_at IS NOT NULL
		  FROM org_erasures WHERE completed_at IS NULL ORDER BY requested_at`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (reconciler.Erasure, error) {
		var (
			e                  reconciler.Erasure
			rep, pool, bak, kk bool
		)
		err := r.Scan(&e.Org, &e.RequestedAt, &rep, &pool, &bak, &kk)
		e.Done = map[string]bool{reconciler.StepReplicas: rep, reconciler.StepPools: pool, reconciler.StepBackups: bak, reconciler.StepKEK: kk}
		return e, err
	})
}

// ErasureReplicas implements reconciler.ErasureStore.
func (s ReconcilerStore) ErasureReplicas(ctx context.Context, org int64) ([]reconciler.ErasureReplica, error) {
	rows, err := s.Pool.Query(ctx, `SELECT r.repo_id, r.node_id FROM replicas r
		  JOIN repos p ON p.id = r.repo_id JOIN nodes n ON n.id = r.node_id
		 WHERE p.org_id = $1 AND n.state <> 'dead' ORDER BY r.repo_id, r.node_id`, org)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (reconciler.ErasureReplica, error) {
		var (
			x    reconciler.ErasureReplica
			repo int64
			node string
		)
		err := r.Scan(&repo, &node)
		x.Repo, x.Node = transport.RepoID(repo), transport.NodeID(node)
		return x, err
	})
}

// DropReplicas implements reconciler.ErasureStore.
func (s ReconcilerStore) DropReplicas(ctx context.Context, org int64) error {
	_, err := s.Pool.Exec(ctx, `DELETE FROM replicas WHERE repo_id IN (SELECT id FROM repos WHERE org_id = $1)`, org)
	return err
}

// ErasurePools implements reconciler.ErasureStore.
func (s ReconcilerStore) ErasurePools(ctx context.Context, org int64) ([]reconciler.ErasurePool, error) {
	rows, err := s.Pool.Query(ctx, `SELECT p.id, p.object_format,
		  coalesce((SELECT array_agg(r.id ORDER BY r.id) FROM repos r WHERE r.pool_id = p.id AND r.deleted_at IS NULL), '{}'),
		  coalesce((SELECT array_agg(pr.node_id ORDER BY pr.node_id) FROM pool_replicas pr
		             JOIN nodes n ON n.id = pr.node_id AND n.state <> 'dead' WHERE pr.pool_id = p.id), '{}')
		  FROM pools p WHERE p.id IN (SELECT pool_id FROM repos WHERE org_id = $1 AND pool_id IS NOT NULL)
		 ORDER BY p.id`, org)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (reconciler.ErasurePool, error) {
		var (
			p       reconciler.ErasurePool
			members []int64
			nodes   []string
		)
		if err := r.Scan(&p.Pool, &p.ObjectFormat, &members, &nodes); err != nil {
			return p, err
		}
		for _, m := range members {
			p.Members = append(p.Members, transport.RepoID(m))
		}
		for _, n := range nodes {
			p.Nodes = append(p.Nodes, transport.NodeID(n))
		}
		return p, nil
	})
}

// DropPool implements reconciler.ErasureStore.
func (s ReconcilerStore) DropPool(ctx context.Context, pool int64) error {
	_, err := s.Pool.Exec(ctx, `DELETE FROM pool_replicas WHERE pool_id = $1`, pool)
	return err
}

// ErasureRepos implements reconciler.ErasureStore.
func (s ReconcilerStore) ErasureRepos(ctx context.Context, org int64) ([]transport.RepoID, error) {
	rows, err := s.Pool.Query(ctx, `SELECT id FROM repos WHERE org_id = $1 ORDER BY id`, org)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (transport.RepoID, error) {
		var id int64
		err := r.Scan(&id)
		return transport.RepoID(id), err
	})
}

// DropBackups implements reconciler.ErasureStore.
func (s ReconcilerStore) DropBackups(ctx context.Context, org int64) error {
	return pgx.BeginTxFunc(ctx, s.Pool, pgx.TxOptions{}, func(tx pgx.Tx) error {
		for _, q := range []string{
			`DELETE FROM restore_jobs WHERE org_id = $1`,
			`DELETE FROM backup_jobs WHERE org_id = $1`,
			`DELETE FROM backups WHERE org_id = $1`,
		} {
			if _, err := tx.Exec(ctx, q, org); err != nil {
				return err
			}
		}
		return nil
	})
}

// MarkKEKDestroyed implements reconciler.ErasureStore.
func (s ReconcilerStore) MarkKEKDestroyed(ctx context.Context, org int64, now time.Time) error {
	_, err := s.Pool.Exec(ctx, `UPDATE org_keks SET destroyed_at = coalesce(destroyed_at, $2) WHERE org_id = $1`, org, now)
	return err
}

// MarkErasure implements reconciler.ErasureStore.
func (s ReconcilerStore) MarkErasure(ctx context.Context, org int64, step string, now time.Time) error {
	col, ok := erasureColumns[step]
	if !ok {
		return fmt.Errorf("store: unknown erasure step %q", step)
	}
	_, err := s.Pool.Exec(ctx, `UPDATE org_erasures SET `+col+` = coalesce(`+col+`, $2), last_error = NULL WHERE org_id = $1`, org, now)
	return err
}

// FailErasure implements reconciler.ErasureStore.
func (s ReconcilerStore) FailErasure(ctx context.Context, org int64, cause error) error {
	_, err := s.Pool.Exec(ctx, `UPDATE org_erasures SET last_error = $2 WHERE org_id = $1`, org, cause.Error())
	return err
}

// FinishErasure implements reconciler.ErasureStore.
func (s ReconcilerStore) FinishErasure(ctx context.Context, org int64) error {
	_, err := s.Pool.Exec(ctx, `SELECT gitdb.finish_org_erasure($1)`, org)
	return err
}

// AdminQuerier is what the erasure helpers need of a pool or connection.
type AdminQuerier interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// ErrNotFound is a missing org or principal.
var ErrNotFound = errors.New("store: not found")

// ErasePrincipal is `gitdb-admin principal erase` (design §11.10), run as the migrator.
func ErasePrincipal(ctx context.Context, q AdminQuerier, id int64) error {
	_, err := q.Exec(ctx, `SELECT gitdb.erase_principal($1)`, id)
	return mapErasure(err)
}

// RequestOrgErasure is `gitdb-admin org erase`, run as the migrator: the org's repos close at
// once and the reconciler does the rest. It returns the org's id.
func RequestOrgErasure(ctx context.Context, q AdminQuerier, org, by string) (int64, error) {
	var id int64
	err := q.QueryRow(ctx, `SELECT id FROM orgs WHERE erased_at IS NULL AND (name = $1 OR id::text = $1)`, org).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, fmt.Errorf("%w: org %q", ErrNotFound, org)
	}
	if err != nil {
		return 0, err
	}
	_, err = q.Exec(ctx, `SELECT gitdb.request_org_erasure($1, $2)`, id, by)
	return id, mapErasure(err)
}

func mapErasure(err error) error {
	var pe *pgconn.PgError
	if errors.As(err, &pe) && pe.Code == "P0002" {
		return fmt.Errorf("%w: %s", ErrNotFound, pe.Message)
	}
	return err
}

// ErasureReport is one org's erasure, for `gitdb-admin org erasure`.
type ErasureReport struct {
	Org                                                                      int64
	RequestedBy                                                              string
	RequestedAt                                                              time.Time
	ReposClosed, ReplicasPurged, PoolsReleased, BackupsDropped, KEKDestroyed *time.Time
	Completed                                                                *time.Time
	LastError                                                                string
}

// OrgErasure reads the erasure of org (a name, erased-org-<id> once complete, or an id).
func OrgErasure(ctx context.Context, q AdminQuerier, org string) (ErasureReport, error) {
	var (
		r   ErasureReport
		msg *string
	)
	err := q.QueryRow(ctx, `SELECT e.org_id, e.requested_by, e.requested_at, e.repos_closed_at, e.replicas_purged_at,
		  e.pools_released_at, e.backups_dropped_at, e.kek_destroyed_at, e.completed_at, e.last_error
		  FROM org_erasures e JOIN orgs o ON o.id = e.org_id WHERE o.name = $1 OR o.id::text = $1`, org).
		Scan(&r.Org, &r.RequestedBy, &r.RequestedAt, &r.ReposClosed, &r.ReplicasPurged, &r.PoolsReleased,
			&r.BackupsDropped, &r.KEKDestroyed, &r.Completed, &msg)
	if errors.Is(err, pgx.ErrNoRows) {
		return r, fmt.Errorf("%w: no erasure of org %q", ErrNotFound, org)
	}
	if msg != nil {
		r.LastError = *msg
	}
	return r, err
}

// DeletedReplicas implements reconciler.ErasureStore. An org being erased is left to the
// erasure, which records its own steps. The claim takes each repo's row lock, as
// admin_restore_repo does, so a restore either wins outright or finds the repo claimed.
func (s ReconcilerStore) DeletedReplicas(ctx context.Context, now time.Time, grace time.Duration, limit int) ([]reconciler.ErasureReplica, error) {
	if _, err := s.Pool.Exec(ctx, `UPDATE repos p SET purge_started_at = now()
		 WHERE p.deleted_at IS NOT NULL AND p.purge_started_at IS NULL
		   AND (p.purge_now OR p.deleted_at <= $1::timestamptz - $2 * interval '1 microsecond')
		   AND NOT EXISTS (SELECT 1 FROM org_erasures e WHERE e.org_id = p.org_id AND e.completed_at IS NULL)`,
		now, grace.Microseconds()); err != nil {
		return nil, err
	}
	rows, err := s.Pool.Query(ctx, `SELECT r.repo_id, r.node_id FROM replicas r
		  JOIN repos p ON p.id = r.repo_id AND p.deleted_at IS NOT NULL AND p.purge_started_at IS NOT NULL
		  JOIN nodes n ON n.id = r.node_id AND n.state <> 'dead'
		 WHERE NOT EXISTS (SELECT 1 FROM org_erasures e WHERE e.org_id = p.org_id AND e.completed_at IS NULL)
		 ORDER BY p.deleted_at, r.repo_id, r.node_id LIMIT $1`, limit)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (reconciler.ErasureReplica, error) {
		var (
			x    reconciler.ErasureReplica
			repo int64
			node string
		)
		err := r.Scan(&repo, &node)
		x.Repo, x.Node = transport.RepoID(repo), transport.NodeID(node)
		return x, err
	})
}

// DropReplica implements reconciler.ErasureStore: the row, and with the last live one the
// rows on dead nodes, which nothing will ever purge.
func (s ReconcilerStore) DropReplica(ctx context.Context, x reconciler.ErasureReplica) error {
	return pgx.BeginTxFunc(ctx, s.Pool, pgx.TxOptions{}, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `DELETE FROM replicas WHERE repo_id = $1 AND node_id = $2`, int64(x.Repo), string(x.Node)); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `DELETE FROM replicas r USING nodes n
			 WHERE r.repo_id = $1 AND n.id = r.node_id AND n.state = 'dead'
			   AND NOT EXISTS (SELECT 1 FROM replicas o JOIN nodes m ON m.id = o.node_id
			                    WHERE o.repo_id = $1 AND m.state <> 'dead')`, int64(x.Repo))
		return err
	})
}
