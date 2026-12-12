package store

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/hyperspike/gitdb/internal/reconciler"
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
func (s ReconcilerStore) PendingScans(ctx context.Context, alive time.Duration, limit int) ([]reconciler.ScanJob, error) {
	rows, err := s.Pool.Query(ctx, `SELECT q.id, q.org_id, q.repo_id, q.generation, q.tips, q.exclude, q.exclude IS NULL, q.attempts,
		coalesce(array_agg(rp.node_id ORDER BY rp.applied_generation DESC, rp.node_id) FILTER (WHERE rp.node_id IS NOT NULL), '{}')
		FROM secret_scan_queue q
		LEFT JOIN replicas rp ON rp.repo_id = q.repo_id AND rp.state <> 'removing' AND rp.applied_generation >= q.generation
		     AND EXISTS (SELECT 1 FROM nodes n WHERE n.id = rp.node_id AND n.state <> 'dead'
		         AND n.last_heartbeat > now() - $1 * interval '1 microsecond')
		WHERE q.done_at IS NULL AND q.next_at <= now()
		GROUP BY q.id ORDER BY q.id LIMIT $2`, alive.Microseconds(), limit)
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
		if err := r.Scan(&j.ID, &j.Org, &repo, &gen, &j.Tips, &j.Exclude, &j.Full, &j.Attempts, &replicas); err != nil {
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
			err := tx.QueryRow(ctx, `INSERT INTO secret_findings (org_id, repo_id, txid, generation, rule_id, category, fingerprint,
				blob_oid, commit_oid, path, line, state, principal_id)
				SELECT q.org_id, q.repo_id, q.txid, q.generation, $2, $3, $4, $5, $6, $7, $8, 'open', q.principal_id
				  FROM secret_scan_queue q
				 WHERE q.id = $1 AND NOT EXISTS (SELECT 1 FROM secret_findings x
				       WHERE x.repo_id = q.repo_id AND x.blob_oid = $5 AND x.fingerprint = $4 AND x.state <> 'blocked')
				RETURNING id`, job.ID, f.RuleID, f.Category, f.Fingerprint, f.BlobOID, nilIfEmpty(f.CommitOID), f.Path, f.Line).Scan(&id)
			if errors.Is(err, pgx.ErrNoRows) {
				continue // already recorded
			}
			if err != nil {
				return err
			}
			added++
			if f.Category != "gitdb_token" {
				continue
			}
			var cred *int64
			if err := tx.QueryRow(ctx, `SELECT gitdb.lookup_leaked_credential($1)`, f.TokenLookup).Scan(&cred); err != nil {
				return err
			}
			if cred == nil {
				continue
			}
			if _, err := tx.Exec(ctx, `UPDATE secret_findings SET credential_id = $2 WHERE id = $1`, id, *cred); err != nil {
				return err
			}
			if public {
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
