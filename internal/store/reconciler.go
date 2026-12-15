package store

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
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
		   AND (r.applied_generation < p.generation OR r.state = 'healing')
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

// AddReplacements implements reconciler.Store (M2.C3, design §7 "Replace replicas"). For each
// repo with a replica on a dead or draining node and fewer than rf replicas on active nodes,
// it adds one healing replica on an active node that is alive and holds no row for the repo,
// choosing the node with the most free space that has fewer than perTarget seeds in flight.
// Repos below quorum go first. Nodes are assumed to be on distinct hosts (anti-affinity by
// node until failure domains exist).
func (s ReconcilerStore) AddReplacements(ctx context.Context, rf, quorum, perTarget int, alive time.Duration, limit int) ([]reconciler.Placement, error) {
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	// One planner at a time; the reconciler is a single leader, but be safe against a
	// second one during a lock handover.
	if _, err := tx.Exec(ctx, `LOCK TABLE replicas IN SHARE ROW EXCLUSIVE MODE`); err != nil {
		return nil, err
	}
	rows, err := tx.Query(ctx, `
		WITH needy AS (
		  SELECT r.repo_id FROM replicas r JOIN nodes n ON n.id = r.node_id
		   WHERE r.state <> 'removing' AND n.state IN ('dead', 'draining')
		   GROUP BY r.repo_id
		)
		SELECT p.id,
		       (SELECT count(*) FROM replicas r JOIN nodes n ON n.id = r.node_id
		         WHERE r.repo_id = p.id AND r.state <> 'removing' AND n.state = 'active') AS good,
		       (SELECT count(*) FROM replicas r JOIN nodes n ON n.id = r.node_id
		         WHERE r.repo_id = p.id AND r.state = 'healthy' AND n.state <> 'dead'
		           AND r.applied_generation = p.generation) AS current,
		       (SELECT array_agg(r.node_id) FROM replicas r WHERE r.repo_id = p.id) AS held
		  FROM needy JOIN repos p ON p.id = needy.repo_id
		 WHERE p.deleted_at IS NULL
		 ORDER BY 3 < $1 DESC, p.id
		 LIMIT $2`, quorum, limit)
	if err != nil {
		return nil, err
	}
	type want struct {
		repo int64
		held map[string]bool
	}
	var wants []want
	for rows.Next() {
		var repo, good, current int64
		var held []string
		if err := rows.Scan(&repo, &good, &current, &held); err != nil {
			rows.Close()
			return nil, err
		}
		if good >= int64(rf) {
			continue
		}
		w := want{repo: repo, held: map[string]bool{}}
		for _, h := range held {
			w.held[h] = true
		}
		wants = append(wants, w)
	}
	rows.Close()
	if err := rows.Err(); err != nil || len(wants) == 0 {
		return nil, err
	}
	type target struct {
		id       string
		free     int64
		inflight int
	}
	trows, err := tx.Query(ctx, `
		SELECT n.id, n.capacity_bytes - n.used_bytes,
		       (SELECT count(*) FROM replicas r WHERE r.node_id = n.id AND r.state = 'healing')
		  FROM nodes n
		 WHERE n.state = 'active' AND n.last_heartbeat > now() - $1 * interval '1 microsecond'`, alive.Microseconds())
	if err != nil {
		return nil, err
	}
	var targets []*target
	for trows.Next() {
		t := &target{}
		if err := trows.Scan(&t.id, &t.free, &t.inflight); err != nil {
			trows.Close()
			return nil, err
		}
		targets = append(targets, t)
	}
	trows.Close()
	if err := trows.Err(); err != nil {
		return nil, err
	}
	var placed []reconciler.Placement
	for _, w := range wants {
		var best *target
		for _, t := range targets {
			if w.held[t.id] || t.inflight >= perTarget {
				continue
			}
			if best == nil || t.free > best.free || (t.free == best.free && t.id < best.id) {
				best = t
			}
		}
		if best == nil {
			continue
		}
		if _, err := tx.Exec(ctx, `INSERT INTO replicas (repo_id, node_id, state, applied_generation) VALUES ($1, $2, 'healing', 0)`,
			w.repo, best.id); err != nil {
			return nil, err
		}
		// A fork's new node joins its pool's replica set (design §8.2); the pool sync loop
		// builds the pool there. Until then the fork heals with its own full copy.
		if _, err := tx.Exec(ctx, `INSERT INTO pool_replicas (pool_id, node_id)
			SELECT pool_id, $2 FROM repos WHERE id = $1 AND pool_id IS NOT NULL ON CONFLICT DO NOTHING`, w.repo, best.id); err != nil {
			return nil, err
		}
		best.inflight++
		placed = append(placed, reconciler.Placement{Repo: transport.RepoID(w.repo), Node: transport.NodeID(best.id)})
	}
	return placed, tx.Commit(ctx)
}

// FinishSeed implements reconciler.Store: once a healing replica is current, it becomes
// healthy and one replica of the repo on a dead (first) or draining node becomes removing,
// in one transaction.
func (s ReconcilerStore) FinishSeed(ctx context.Context, repo transport.RepoID, node transport.NodeID) (bool, error) {
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	tag, err := tx.Exec(ctx, `UPDATE replicas r SET state = 'healthy', updated_at = now()
		  FROM repos p
		 WHERE p.id = r.repo_id AND r.repo_id = $1 AND r.node_id = $2
		   AND r.state = 'healing' AND r.applied_generation >= p.generation`, int64(repo), string(node))
	if err != nil || tag.RowsAffected() == 0 {
		return false, err
	}
	if _, err := tx.Exec(ctx, `UPDATE replicas SET state = 'removing', updated_at = now()
		 WHERE (repo_id, node_id) = (
		   SELECT r.repo_id, r.node_id FROM replicas r JOIN nodes n ON n.id = r.node_id
		    WHERE r.repo_id = $1 AND r.state <> 'removing' AND n.state IN ('dead', 'draining')
		    ORDER BY n.state = 'dead' DESC, r.node_id LIMIT 1)`, int64(repo)); err != nil {
		return false, err
	}
	return true, tx.Commit(ctx)
}

// SetNodeState is the operator's `gitdb-admin node drain|undrain|dead` (M2.L1), run as the
// migrator. drain: active → draining; undrain: draining → active; dead: any → dead. A dead
// node is never brought back here: its replicas have been, or are being, replaced.
func SetNodeState(ctx context.Context, dsn, id, action string) (string, error) {
	pool, err := Open(ctx, dsn)
	if err != nil {
		return "", err
	}
	defer pool.Close()
	return setNodeState(ctx, pool, id, action)
}

// setNodeState is SetNodeState on an open pool, as the migrator or gitdb_operator.
func setNodeState(ctx context.Context, pool *pgxpool.Pool, id, action string) (string, error) {
	from, to := map[string][]string{
		"drain": {"active"}, "undrain": {"draining"}, "dead": {"active", "draining"},
	}[action], map[string]string{"drain": "draining", "undrain": "active", "dead": "dead"}[action]
	if to == "" {
		return "", fmt.Errorf("store: unknown node action %q", action)
	}
	var prev string
	err := pgx.BeginTxFunc(ctx, pool, pgx.TxOptions{}, func(tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `SELECT state FROM nodes WHERE id = $1 FOR UPDATE`, id).Scan(&prev); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return fmt.Errorf("store: no node %q", id)
			}
			return err
		}
		if prev == to {
			return nil
		}
		if !slices.Contains(from, prev) {
			return fmt.Errorf("store: node %s is %s; %s needs it %s", id, prev, action, strings.Join(from, " or "))
		}
		if _, err := tx.Exec(ctx, `UPDATE nodes SET state = $2 WHERE id = $1`, id, to); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `INSERT INTO audit_log (org_id, actor_id, credential_id, action, target)
			VALUES (NULL, NULL, NULL, $1, jsonb_build_object('node', $2::text, 'from', $3::text))`, "node."+action, id, prev)
		return err
	})
	return prev, err
}
