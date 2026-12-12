package store

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/hyperspike/gitdb/internal/reconciler"
	"github.com/hyperspike/gitdb/internal/transport"
)

// ReconcilerStore is reconciler.Store over PostgreSQL, run as gitdb_reconciler. Its RLS
// policies are USING (true) table by table (design §11.7), so no org context is needed.
type ReconcilerStore struct {
	Pool *pgxpool.Pool
}

var _ reconciler.Store = ReconcilerStore{}

// MarkDead implements reconciler.Store.
func (s ReconcilerStore) MarkDead(ctx context.Context, age time.Duration) ([]string, error) {
	rows, err := s.Pool.Query(ctx, `UPDATE nodes SET state = 'dead'
		WHERE state <> 'dead' AND last_heartbeat < now() - $1 * interval '1 microsecond' RETURNING id`, age.Microseconds())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// AbortStale implements reconciler.Store.
func (s ReconcilerStore) AbortStale(ctx context.Context, age time.Duration) (int64, error) {
	tag, err := s.Pool.Exec(ctx, `UPDATE txns SET state = 'aborted', finished_at = now()
		WHERE state IN ('preparing', 'promoted') AND started_at < now() - $1 * interval '1 microsecond'`, age.Microseconds())
	return tag.RowsAffected(), err
}

// Lagging implements reconciler.Store. A replica counts as lagging from when it fell behind:
// the commit of applied_generation + 1, or its own last change if that is later (a replica
// just added for seeding). That ref_log row may be pruned, in which case it has been behind
// for a long time.
func (s ReconcilerStore) Lagging(ctx context.Context, lag, alive time.Duration, quorum, limit int) ([]reconciler.Lag, error) {
	rows, err := s.Pool.Query(ctx, `
		WITH cur AS (
		  SELECT r.repo_id, count(*) FILTER (WHERE r.state = 'healthy' AND r.applied_generation = p.generation) AS current
		    FROM replicas r JOIN repos p ON p.id = r.repo_id
		   GROUP BY r.repo_id
		)
		SELECT r.repo_id, r.node_id, r.state, r.applied_generation, p.generation
		  FROM replicas r
		  JOIN repos p ON p.id = r.repo_id
		  JOIN nodes n ON n.id = r.node_id
		  JOIN cur c ON c.repo_id = r.repo_id
		 WHERE r.state IN ('healthy', 'healing')
		   AND p.deleted_at IS NULL AND p.tier = 'hot'
		   AND n.state <> 'dead' AND n.last_heartbeat > now() - $2 * interval '1 microsecond'
		   AND r.applied_generation < p.generation
		   AND GREATEST(r.updated_at,
		         COALESCE((SELECT l.committed_at FROM ref_log l
		                    WHERE l.repo_id = r.repo_id AND l.generation = r.applied_generation + 1),
		                  '-infinity')) < now() - $1 * interval '1 microsecond'
		 ORDER BY (c.current < $3) DESC, r.repo_id, r.node_id
		 LIMIT $4`, lag.Microseconds(), alive.Microseconds(), quorum, limit)
	if err != nil {
		return nil, err
	}
	var lags []reconciler.Lag
	var repos []int64
	for rows.Next() {
		var l reconciler.Lag
		var repo, applied, target int64
		var node string
		if err := rows.Scan(&repo, &node, &l.State, &applied, &target); err != nil {
			rows.Close()
			return nil, err
		}
		l.Repo, l.Node, l.Applied, l.Target = transport.RepoID(repo), transport.NodeID(node), transport.Generation(applied), transport.Generation(target)
		lags = append(lags, l)
		repos = append(repos, repo)
	}
	rows.Close()
	if err := rows.Err(); err != nil || len(lags) == 0 {
		return lags, err
	}
	sib, err := s.Pool.Query(ctx, `
		SELECT r.repo_id, r.node_id, r.applied_generation, n.active_upload_packs + n.bulk_queue_depth
		  FROM replicas r JOIN nodes n ON n.id = r.node_id
		 WHERE r.repo_id = ANY($1) AND r.state = 'healthy'
		   AND n.state <> 'dead' AND n.last_heartbeat > now() - $2 * interval '1 microsecond'`, repos, alive.Microseconds())
	if err != nil {
		return nil, err
	}
	defer sib.Close()
	by := map[transport.RepoID][]reconciler.Sibling{}
	for sib.Next() {
		var repo, applied int64
		var node string
		var load int32
		if err := sib.Scan(&repo, &node, &applied, &load); err != nil {
			return nil, err
		}
		by[transport.RepoID(repo)] = append(by[transport.RepoID(repo)],
			reconciler.Sibling{Node: transport.NodeID(node), Applied: transport.Generation(applied), Load: load})
	}
	if err := sib.Err(); err != nil {
		return nil, err
	}
	for i := range lags {
		lags[i].Siblings = by[lags[i].Repo]
	}
	return lags, nil
}
