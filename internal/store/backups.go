package store

import (
	"context"
	"encoding/hex"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/hyperspike/gitdb/internal/keys"
	"github.com/hyperspike/gitdb/internal/reconciler"
	"github.com/hyperspike/gitdb/internal/transport"
)

// ClaimBackups implements reconciler.BackupStore. Candidates are read without locking repos
// (pushes update them); each is then claimed by an upsert on backup_jobs that only succeeds
// when no live lease or retry wait is in the way, so two reconcilers never take one repo.
func (s ReconcilerStore) ClaimBackups(ctx context.Context, now time.Time, every, full time.Duration, chain int,
	lease, alive time.Duration, limit int) ([]reconciler.BackupJob, error) {
	rows, err := s.Pool.Query(ctx, `WITH last AS (
		  SELECT DISTINCT ON (b.repo_id) b.repo_id, b.generation, b.tips, b.created_at
		    FROM backups b ORDER BY b.repo_id, b.generation DESC, b.created_at DESC),
		lastfull AS (
		  SELECT DISTINCT ON (b.repo_id) b.repo_id, b.generation, b.created_at
		    FROM backups b WHERE b.kind = 'full' ORDER BY b.repo_id, b.generation DESC)
		SELECT r.id, r.org_id, r.object_format, r.generation, coalesce(l.generation, 0), coalesce(l.tips, '{}'),
		       (lf.repo_id IS NULL OR lf.created_at <= $1::timestamptz - $3::bigint * interval '1 microsecond'
		        OR (SELECT count(*) FROM backups b WHERE b.repo_id = r.id AND b.kind = 'incremental'
		                                             AND b.generation > lf.generation) >= $4),
		       pick.node_id, coalesce(j.failures, 0)
		  FROM repos r
		  LEFT JOIN last l ON l.repo_id = r.id
		  LEFT JOIN lastfull lf ON lf.repo_id = r.id
		  LEFT JOIN backup_jobs j ON j.repo_id = r.id
		  CROSS JOIN LATERAL (
		    SELECT rp.node_id FROM replicas rp
		      JOIN nodes n ON n.id = rp.node_id AND n.state = 'active'
		           AND n.last_heartbeat > now() - $6::bigint * interval '1 microsecond'
		     WHERE rp.repo_id = r.id AND rp.state = 'healthy' AND rp.applied_generation = r.generation
		     ORDER BY rp.node_id LIMIT 1) pick
		 WHERE r.deleted_at IS NULL AND r.generation > 0
		   AND (l.repo_id IS NULL
		        OR (r.generation > l.generation AND l.created_at <= $1::timestamptz - $2::bigint * interval '1 microsecond')
		        -- A consolidating full: the chain ends in incrementals and its full is older than
		        -- full, so retention can let the old chain go (design §11.10).
		        OR (lf.created_at <= $1::timestamptz - $3::bigint * interval '1 microsecond'
		            AND l.created_at <= $1::timestamptz - $2::bigint * interval '1 microsecond'
		            AND EXISTS (SELECT 1 FROM backups b WHERE b.repo_id = r.id AND b.kind = 'incremental' AND b.generation > lf.generation)))
		   AND (j.repo_id IS NULL OR ((j.started_at IS NULL OR j.started_at <= $1::timestamptz - $5::bigint * interval '1 microsecond')
		                              AND j.retry_at <= $1::timestamptz))
		 ORDER BY l.created_at NULLS FIRST, r.id LIMIT $7`,
		now, every.Microseconds(), full.Microseconds(), chain, lease.Microseconds(), alive.Microseconds(), limit)
	if err != nil {
		return nil, err
	}
	cands, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (reconciler.BackupJob, error) {
		var (
			j          reconciler.BackupJob
			repo, gen  int64
			base       int64
			tips       [][]byte
			isFull     bool
			node       string
			failures32 int32
		)
		if err := r.Scan(&repo, &j.Org, &j.ObjectFormat, &gen, &base, &tips, &isFull, &node, &failures32); err != nil {
			return j, err
		}
		j.Repo, j.Generation, j.Node, j.Failures = transport.RepoID(repo), transport.Generation(gen), transport.NodeID(node), int(failures32)
		j.Kind = "full"
		if !isFull {
			j.Kind, j.Base = "incremental", transport.Generation(base)
			for _, t := range tips {
				j.BaseTips = append(j.BaseTips, hex.EncodeToString(t))
			}
		}
		return j, nil
	})
	if err != nil {
		return nil, err
	}
	var jobs []reconciler.BackupJob
	for _, j := range cands {
		var got int64
		err := s.Pool.QueryRow(ctx, `INSERT INTO backup_jobs (repo_id, org_id, started_at) VALUES ($1, $2, $3)
			ON CONFLICT (repo_id) DO UPDATE SET started_at = $3,
			       sweep = backup_jobs.sweep OR backup_jobs.started_at IS NOT NULL -- an attempt that never finished
			 WHERE (backup_jobs.started_at IS NULL OR backup_jobs.started_at <= $3::timestamptz - $4::bigint * interval '1 microsecond')
			   AND backup_jobs.retry_at <= $3::timestamptz
			RETURNING repo_id`, int64(j.Repo), j.Org, now, lease.Microseconds()).Scan(&got)
		if err == pgx.ErrNoRows {
			continue // another reconciler took it
		}
		if err != nil {
			return jobs, err
		}
		jobs = append(jobs, j)
	}
	return jobs, nil
}

// FinishBackup implements reconciler.BackupStore. A repeat of the same bundle (a lease that
// expired mid-upload) replaces the row, matching the object it overwrote.
func (s ReconcilerStore) FinishBackup(ctx context.Context, j reconciler.BackupJob, res transport.BackupResult, h *keys.Header, now time.Time) error {
	tips := make([][]byte, 0, len(res.Tips))
	for _, t := range res.Tips {
		b, err := hex.DecodeString(t)
		if err != nil {
			return err
		}
		tips = append(tips, b)
	}
	var base *int64
	if j.Kind == "incremental" {
		b := int64(j.Base)
		base = &b
	}
	return pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `INSERT INTO backups (repo_id, org_id, generation, kind, base_generation, object_key, sha256, bytes,
			  wrapped_dek, kek_version, kek_ref, tips, created_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13)
			ON CONFLICT (repo_id, generation, kind) DO UPDATE SET object_key = excluded.object_key, sha256 = excluded.sha256,
			  bytes = excluded.bytes, wrapped_dek = excluded.wrapped_dek, kek_version = excluded.kek_version,
			  kek_ref = excluded.kek_ref, tips = excluded.tips, created_at = excluded.created_at, verified_at = NULL`,
			int64(j.Repo), j.Org, int64(j.Generation), j.Kind, base, res.Key, res.SHA256, res.Bytes,
			h.WrappedDEK, h.KEKVersion, h.KEKRef, tips, now); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `UPDATE backup_jobs SET started_at = NULL, failures = 0, last_error = NULL, retry_at = '-infinity'
			WHERE repo_id = $1`, int64(j.Repo))
		return err
	})
}

// FailBackup implements reconciler.BackupStore.
func (s ReconcilerStore) FailBackup(ctx context.Context, j reconciler.BackupJob, retry time.Time, count bool, cause error) error {
	_, err := s.Pool.Exec(ctx, `UPDATE backup_jobs SET started_at = NULL, retry_at = $2, sweep = true,
		failures = failures + CASE WHEN $3 THEN 1 ELSE 0 END, last_error = $4 WHERE repo_id = $1`,
		int64(j.Repo), retry, count, cause.Error())
	return err
}

// RecordOrgKEK implements reconciler.BackupStore.
func (s ReconcilerStore) RecordOrgKEK(ctx context.Context, org int64, ref string, now time.Time) error {
	_, err := s.Pool.Exec(ctx, `INSERT INTO org_keks (org_id, kek_ref, created_at, rotated_at) VALUES ($1, $2, $3, $3)
		ON CONFLICT (org_id) DO NOTHING`, org, ref, now)
	return err
}

// DueKEKRotations implements reconciler.BackupStore.
func (s ReconcilerStore) DueKEKRotations(ctx context.Context, now time.Time, every time.Duration) ([]int64, error) {
	rows, err := s.Pool.Query(ctx, `SELECT org_id FROM org_keks WHERE destroyed_at IS NULL
		AND rotated_at <= $1::timestamptz - $2::bigint * interval '1 microsecond' ORDER BY org_id`, now, every.Microseconds())
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[int64])
}

// OrgBackups implements reconciler.BackupStore.
func (s ReconcilerStore) OrgBackups(ctx context.Context, org int64, version int) ([]reconciler.Backup, error) {
	rows, err := s.Pool.Query(ctx, `SELECT repo_id, org_id, generation, kind, wrapped_dek, kek_version, coalesce(aad_org_id, 0)
		FROM backups WHERE org_id = $1 AND kek_version < $2 ORDER BY repo_id, generation`, org, version)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (reconciler.Backup, error) {
		var (
			b         reconciler.Backup
			repo, gen int64
			ver       int32
		)
		err := r.Scan(&repo, &b.Org, &gen, &b.Kind, &b.WrappedDEK, &ver, &b.AADOrg)
		b.Repo, b.Generation, b.KEKVersion = transport.RepoID(repo), transport.Generation(gen), int(ver)
		return b, err
	})
}

// Rewrapped implements reconciler.BackupStore. Only a row still as read is changed: one whose
// repo moved to another org meanwhile has a wrapping under that org's KEK (M5.M1).
func (s ReconcilerStore) Rewrapped(ctx context.Context, b reconciler.Backup, wrapped []byte, version int) error {
	_, err := s.Pool.Exec(ctx, `UPDATE backups SET wrapped_dek = $4, kek_version = $5
		WHERE repo_id = $1 AND generation = $2 AND kind = $3 AND org_id = $6 AND kek_version = $7`,
		int64(b.Repo), int64(b.Generation), b.Kind, wrapped, version, b.Org, b.KEKVersion)
	return err
}

// FinishKEKRotation implements reconciler.BackupStore.
func (s ReconcilerStore) FinishKEKRotation(ctx context.Context, org int64, now time.Time) error {
	_, err := s.Pool.Exec(ctx, `UPDATE org_keks SET rotated_at = $2 WHERE org_id = $1`, org, now)
	return err
}

// BackupStatus implements reconciler.BackupStore. Ages come from ref_log's commit times and
// PostgreSQL's clock.
func (s ReconcilerStore) BackupStatus(ctx context.Context, _ time.Time, every time.Duration) (reconciler.BackupStatus, error) {
	var (
		st      reconciler.BackupStatus
		oldest  float64
		overdue int64
	)
	err := s.Pool.QueryRow(ctx, `WITH last AS (
		  SELECT repo_id, max(generation) AS generation FROM backups GROUP BY repo_id),
		since AS (
		  SELECT rl.committed_at FROM repos r
		    LEFT JOIN last l ON l.repo_id = r.id
		    JOIN ref_log rl ON rl.repo_id = r.id AND rl.generation = coalesce(l.generation, 0) + 1
		   WHERE r.deleted_at IS NULL AND r.generation > coalesce(l.generation, 0))
		SELECT coalesce(extract(epoch FROM now() - min(committed_at)), 0)::float8,
		       count(*) FILTER (WHERE committed_at <= now() - 2 * $1::bigint * interval '1 microsecond')
		  FROM since`, every.Microseconds()).Scan(&oldest, &overdue)
	st.OldestUnbacked = time.Duration(oldest * float64(time.Second))
	st.Overdue = int(overdue)
	return st, err
}

// ExpiredBackups implements reconciler.BackupStore. A repo's restore points inside retention
// are its bundles made after cutoff and the last one made at or before it; every chain they
// need starts at or after the last full made at or before cutoff, so anything older goes. A
// repo deleted before cutoff has nothing left to restore.
func (s ReconcilerStore) ExpiredBackups(ctx context.Context, cutoff time.Time, limit int) ([]reconciler.ExpiredBackup, error) {
	rows, err := s.Pool.Query(ctx, `WITH anchor AS (
		  SELECT DISTINCT ON (repo_id) repo_id, created_at, generation FROM backups
		   WHERE kind = 'full' AND created_at <= $1 ORDER BY repo_id, created_at DESC, generation DESC)
		SELECT b.repo_id, b.generation, b.kind, b.object_key
		  FROM backups b
		  JOIN repos r ON r.id = b.repo_id
		  LEFT JOIN anchor a ON a.repo_id = b.repo_id
		 WHERE (r.deleted_at IS NOT NULL AND r.deleted_at <= $1)
		    OR (a.repo_id IS NOT NULL AND (b.created_at, b.generation) < (a.created_at, a.generation))
		 ORDER BY b.created_at LIMIT $2`, cutoff, limit)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (reconciler.ExpiredBackup, error) {
		var (
			b         reconciler.ExpiredBackup
			repo, gen int64
		)
		err := r.Scan(&repo, &gen, &b.Kind, &b.Key)
		b.Repo, b.Generation = transport.RepoID(repo), transport.Generation(gen)
		return b, err
	})
}

// DropBackup implements reconciler.BackupStore.
func (s ReconcilerStore) DropBackup(ctx context.Context, b reconciler.ExpiredBackup) error {
	_, err := s.Pool.Exec(ctx, `DELETE FROM backups WHERE repo_id = $1 AND generation = $2 AND kind = $3`,
		int64(b.Repo), int64(b.Generation), b.Kind)
	return err
}

// ClaimSweeps implements reconciler.BackupStore: repos marked for a sweep whose backup isn't
// leased, leased now for the sweep so no backup uploads meanwhile.
func (s ReconcilerStore) ClaimSweeps(ctx context.Context, now time.Time, lease time.Duration, limit int) ([]reconciler.Sweep, error) {
	rows, err := s.Pool.Query(ctx, `UPDATE backup_jobs j SET started_at = $1
		  FROM (SELECT repo_id FROM backup_jobs
		         WHERE sweep AND (started_at IS NULL OR started_at <= $1::timestamptz - $2::bigint * interval '1 microsecond')
		         ORDER BY repo_id LIMIT $3 FOR UPDATE SKIP LOCKED) due
		 WHERE j.repo_id = due.repo_id
		RETURNING j.repo_id, coalesce((SELECT array_agg(b.object_key) FROM backups b WHERE b.repo_id = j.repo_id), '{}')`,
		now, lease.Microseconds(), limit)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (reconciler.Sweep, error) {
		var (
			w    reconciler.Sweep
			repo int64
		)
		err := r.Scan(&repo, &w.Keep)
		w.Repo = transport.RepoID(repo)
		return w, err
	})
}

// FinishSweep implements reconciler.BackupStore: releases the lease and, with done, the mark.
func (s ReconcilerStore) FinishSweep(ctx context.Context, repo transport.RepoID, done bool) error {
	_, err := s.Pool.Exec(ctx, `UPDATE backup_jobs SET started_at = NULL, sweep = sweep AND NOT $2 WHERE repo_id = $1`, int64(repo), done)
	return err
}
