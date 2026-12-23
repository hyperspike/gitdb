package store

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/hyperspike/gitdb/internal/reconciler"
	"github.com/hyperspike/gitdb/internal/router"
	"github.com/hyperspike/gitdb/internal/transport"
)

// QueueBaselines implements reconciler.ScanStore.
func (s ReconcilerStore) QueueBaselines(ctx context.Context, rulesVersion string, limit int) (int, error) {
	queued := 0
	err := pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT r.id, r.org_id, r.generation,
			coalesce(array_agg(f.target) FILTER (WHERE f.target IS NOT NULL), '{}')
			FROM repos r
			LEFT JOIN secret_scan_baselines b ON b.repo_id = r.id
			LEFT JOIN refs f ON f.repo_id = r.id
			WHERE r.deleted_at IS NULL AND (b.repo_id IS NULL OR b.rules_version <> $1)
			  -- An import's own scan goes first, or this one would record its findings as open.
			  AND NOT EXISTS (SELECT 1 FROM secret_scan_queue q WHERE q.repo_id = r.id AND q.reason = 'import' AND q.done_at IS NULL)
			GROUP BY r.id ORDER BY r.id LIMIT $2`, rulesVersion, limit)
		if err != nil {
			return err
		}
		type todo struct {
			repo, org, gen int64
			tips           [][]byte
		}
		list, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (todo, error) {
			var t todo
			return t, r.Scan(&t.repo, &t.org, &t.gen, &t.tips)
		})
		if err != nil {
			return err
		}
		for _, t := range list {
			if len(t.tips) > 0 {
				if _, err := tx.Exec(ctx, `INSERT INTO secret_scan_queue (org_id, repo_id, reason, generation, tips, rules_version)
					VALUES ($1, $2, 'baseline', $3, $4, $5)`, t.org, t.repo, t.gen, t.tips, rulesVersion); err != nil {
					return err
				}
				queued++
			}
			if _, err := tx.Exec(ctx, `INSERT INTO secret_scan_baselines (repo_id, org_id, rules_version) VALUES ($1, $2, $3)
				ON CONFLICT (repo_id) DO UPDATE SET rules_version = excluded.rules_version, queued_at = now()`,
				t.repo, t.org, rulesVersion); err != nil {
				return err
			}
		}
		return nil
	})
	return queued, err
}

// PendingScans implements reconciler.ScanStore.
func (s ReconcilerStore) PendingScans(ctx context.Context, imports bool, alive time.Duration, limit int) ([]reconciler.ScanJob, error) {
	rows, err := s.Pool.Query(ctx, `SELECT q.id, q.org_id, q.repo_id, q.generation, q.tips, q.exclude, q.exclude IS NULL, q.reason = 'import', q.attempts,
		coalesce(array_agg(rp.node_id ORDER BY rp.applied_generation DESC, rp.node_id) FILTER (WHERE rp.node_id IS NOT NULL), '{}')
		FROM secret_scan_queue q
		LEFT JOIN replicas rp ON rp.repo_id = q.repo_id AND rp.state <> 'removing' AND rp.applied_generation >= q.generation
		     AND EXISTS (SELECT 1 FROM nodes n WHERE n.id = rp.node_id AND n.state <> 'dead'
		         AND n.last_heartbeat > now() - $1 * interval '1 microsecond')
		WHERE q.done_at IS NULL AND q.next_at <= now() AND (q.reason = 'import') = $3
		  -- A baseline queued before an import would record the import's findings as open.
		  AND NOT (q.reason = 'baseline' AND EXISTS (SELECT 1 FROM secret_scan_queue i
		           WHERE i.repo_id = q.repo_id AND i.reason = 'import' AND i.done_at IS NULL))
		GROUP BY q.id ORDER BY q.id LIMIT $2`, alive.Microseconds(), limit, imports)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (reconciler.ScanJob, error) {
		var (
			j        reconciler.ScanJob
			repo     int64
			gen      int64
			replicas []string
		)
		if err := r.Scan(&j.ID, &j.Org, &repo, &gen, &j.Tips, &j.Exclude, &j.Full, &j.Import, &j.Attempts, &replicas); err != nil {
			return j, err
		}
		j.Repo, j.Generation = transport.RepoID(repo), transport.Generation(gen)
		for _, n := range replicas {
			j.Replicas = append(j.Replicas, transport.NodeID(n))
		}
		return j, nil
	})
}

// FinishScan implements reconciler.ScanStore.
func (s ReconcilerStore) FinishScan(ctx context.Context, job reconciler.ScanJob, findings []transport.SecretFinding) (added, revoked int, err error) {
	// Under the repo's org: revoke_leaked_credential runs as gitdb_owner, which the org fence
	// on secret_findings binds.
	err = SecureTx(ctx, s.Pool, job.Org, func(tx pgx.Tx) error {
		added, revoked = 0, 0
		var public bool
		if err := tx.QueryRow(ctx, `SELECT public_read FROM repos WHERE id = $1`, int64(job.Repo)).Scan(&public); err != nil {
			return err
		}
		for _, f := range findings {
			var id int64
			var cred *int64
			if f.Category == "gitdb_token" {
				if err := tx.QueryRow(ctx, `SELECT gitdb.lookup_leaked_credential($1)`, f.TokenLookup).Scan(&cred); err != nil {
					return err
				}
			}
			// Nobody could have fixed old history before it came, so an import's findings are
			// bypassed. A live token still has to be dealt with.
			state, reason := router.FindingOpen, (*string)(nil)
			if job.Import && cred == nil {
				imported := "imported"
				state, reason = router.FindingBypassed, &imported
			}
			err := tx.QueryRow(ctx, `INSERT INTO secret_findings (org_id, repo_id, txid, generation, rule_id, category, fingerprint,
				blob_oid, commit_oid, path, line, state, bypass_reason, credential_id, principal_id)
				SELECT q.org_id, q.repo_id, q.txid, q.generation, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, q.principal_id
				  FROM secret_scan_queue q
				 WHERE q.id = $1 AND NOT EXISTS (SELECT 1 FROM secret_findings x
				       WHERE x.repo_id = q.repo_id AND x.blob_oid = $5 AND x.fingerprint = $4 AND x.state <> 'blocked')
				RETURNING id`, job.ID, f.RuleID, f.Category, f.Fingerprint, f.BlobOID, nilIfEmpty(f.CommitOID), f.Path, f.Line, state, reason, cred).Scan(&id)
			if errors.Is(err, pgx.ErrNoRows) {
				continue // already recorded
			}
			if err != nil {
				return err
			}
			added++
			if cred != nil && public {
				var ok bool
				if err := tx.QueryRow(ctx, `SELECT gitdb.revoke_leaked_credential($1)`, id).Scan(&ok); err != nil {
					return err
				}
				if ok {
					revoked++
				}
			}
		}
		_, err := tx.Exec(ctx, `UPDATE secret_scan_queue SET done_at = now(), attempts = attempts + 1, last_error = NULL WHERE id = $1`, job.ID)
		return err
	})
	return added, revoked, err
}

// FailScan implements reconciler.ScanStore.
func (s ReconcilerStore) FailScan(ctx context.Context, job reconciler.ScanJob, backoff time.Duration, cause error) error {
	_, err := s.Pool.Exec(ctx, `UPDATE secret_scan_queue SET attempts = attempts + 1, next_at = now() + $2 * interval '1 microsecond',
		last_error = $3 WHERE id = $1`, job.ID, backoff.Microseconds(), cause.Error())
	return err
}

// ClaimMaintenance implements reconciler.MaintStore. Liveness uses PostgreSQL's clock, as
// heartbeats do; the schedule uses the reconciler's.
func (s ReconcilerStore) ClaimMaintenance(ctx context.Context, now time.Time, every, lease, alive time.Duration, limit int) ([]reconciler.MaintJob, error) {
	rows, err := s.Pool.Query(ctx, `WITH due AS (
		  SELECT DISTINCT ON (rp.repo_id) rp.repo_id, rp.node_id, rp.maintained_at
		    FROM replicas rp
		    JOIN repos p ON p.id = rp.repo_id AND p.deleted_at IS NULL
		    JOIN nodes n ON n.id = rp.node_id AND n.state = 'active'
		         AND n.last_heartbeat > now() - $4 * interval '1 microsecond'
		   WHERE rp.state = 'healthy' AND rp.applied_generation = p.generation
		     AND rp.maintained_at <= $1::timestamptz - $2 * interval '1 microsecond'
		     AND NOT EXISTS (SELECT 1 FROM replicas o WHERE o.repo_id = rp.repo_id
		                        AND o.maint_started_at > $1::timestamptz - $3 * interval '1 microsecond')
		   ORDER BY rp.repo_id, rp.maintained_at, rp.node_id),
		picked AS (SELECT repo_id, node_id FROM due ORDER BY maintained_at, repo_id LIMIT $5)
		UPDATE replicas r SET maint_started_at = $1 FROM picked
		 WHERE r.repo_id = picked.repo_id AND r.node_id = picked.node_id
		RETURNING r.repo_id, r.node_id`, now, every.Microseconds(), lease.Microseconds(), alive.Microseconds(), limit)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (reconciler.MaintJob, error) {
		var (
			repo int64
			node string
		)
		err := r.Scan(&repo, &node)
		return reconciler.MaintJob{Repo: transport.RepoID(repo), Node: transport.NodeID(node)}, err
	})
}

// FinishMaintenance implements reconciler.MaintStore.
func (s ReconcilerStore) FinishMaintenance(ctx context.Context, job reconciler.MaintJob, now time.Time) error {
	_, err := s.Pool.Exec(ctx, `UPDATE replicas SET maintained_at = $3, maint_started_at = NULL
		WHERE repo_id = $1 AND node_id = $2`, int64(job.Repo), string(job.Node), now)
	return err
}

// DuePoolSyncs implements reconciler.PoolStore.
func (s ReconcilerStore) DuePoolSyncs(ctx context.Context, now time.Time, every, weekly, alive time.Duration, limit int) ([]reconciler.PoolJob, error) {
	rows, err := s.Pool.Query(ctx, `SELECT pr.pool_id, pr.node_id, p.object_format,
		  pr.maintained_at <= $1::timestamptz - $3 * interval '1 microsecond',
		  coalesce((SELECT array_agg(r.id ORDER BY r.id) FROM repos r WHERE r.pool_id = pr.pool_id AND r.deleted_at IS NULL), '{}')
		  FROM pool_replicas pr
		  JOIN pools p ON p.id = pr.pool_id
		  JOIN nodes n ON n.id = pr.node_id AND n.state = 'active'
		       AND n.last_heartbeat > now() - $4 * interval '1 microsecond'
		 WHERE coalesce(pr.synced_at, '-infinity') <= $1::timestamptz - $2 * interval '1 microsecond'
		 ORDER BY pr.synced_at NULLS FIRST, pr.pool_id, pr.node_id LIMIT $5`,
		now, every.Microseconds(), weekly.Microseconds(), alive.Microseconds(), limit)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (reconciler.PoolJob, error) {
		var (
			j       reconciler.PoolJob
			node    string
			members []int64
		)
		if err := r.Scan(&j.Pool, &node, &j.ObjectFormat, &j.Repack, &members); err != nil {
			return j, err
		}
		j.Node = transport.NodeID(node)
		for _, m := range members {
			j.Members = append(j.Members, transport.RepoID(m))
		}
		return j, nil
	})
}

// FinishPoolSync implements reconciler.PoolStore.
func (s ReconcilerStore) FinishPoolSync(ctx context.Context, job reconciler.PoolJob, now time.Time) error {
	_, err := s.Pool.Exec(ctx, `UPDATE pool_replicas SET synced_at = $3,
		maintained_at = CASE WHEN $4 THEN $3 ELSE maintained_at END WHERE pool_id = $1 AND node_id = $2`,
		job.Pool, string(job.Node), now, job.Repack)
	return err
}
