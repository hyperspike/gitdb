package store

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/hyperspike/gitdb/internal/reconciler"
	"github.com/hyperspike/gitdb/internal/reflog"
	"github.com/hyperspike/gitdb/internal/transport"
)

// RestorePrincipal is the system:restore principal: ref_log rows of restores carry it (design
// §9.2). Migration 0017 creates it with this id.
const RestorePrincipal = -1

// Chain implements reconciler.RestoreStore. Each incremental's base is the backup before it;
// at a generation with both kinds the full bundle ends the chain.
func (s ReconcilerStore) Chain(ctx context.Context, repo transport.RepoID, gen transport.Generation) ([]reconciler.ChainLink, error) {
	rows, err := s.Pool.Query(ctx, `SELECT org_id, generation, kind, coalesce(base_generation, 0), object_key, wrapped_dek, kek_version,
		       coalesce(aad_org_id, 0)
		FROM backups WHERE repo_id = $1 AND generation <= $2 ORDER BY generation DESC, kind = 'full' DESC`, int64(repo), int64(gen))
	if err != nil {
		return nil, err
	}
	links, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (reconciler.ChainLink, error) {
		var (
			l            reconciler.ChainLink
			g, base      int64
			kekVersion32 int32
		)
		err := r.Scan(&l.Org, &g, &l.Kind, &base, &l.Key, &l.WrappedDEK, &kekVersion32, &l.AADOrg)
		l.Repo, l.Generation, l.Base, l.KEKVersion = repo, transport.Generation(g), transport.Generation(base), int(kekVersion32)
		return l, err
	})
	if err != nil || len(links) == 0 {
		return nil, err
	}
	byGen := map[transport.Generation]reconciler.ChainLink{}
	for _, l := range links {
		if _, ok := byGen[l.Generation]; !ok { // the full one, when both exist
			byGen[l.Generation] = l
		}
	}
	var chain []reconciler.ChainLink
	for l := links[0]; ; {
		chain = append(chain, l)
		if l.Kind == "full" {
			break
		}
		next, ok := byGen[l.Base]
		if !ok || len(chain) > 10_000 {
			return nil, fmt.Errorf("store: backup chain of repo %d is broken at generation %d", repo, l.Base)
		}
		l = next
	}
	for i, j := 0, len(chain)-1; i < j; i, j = i+1, j-1 {
		chain[i], chain[j] = chain[j], chain[i]
	}
	return chain, nil
}

// RefsAt implements reconciler.RestoreStore by replaying ref_log.
func (s ReconcilerStore) RefsAt(ctx context.Context, repo transport.RepoID, gen transport.Generation) (map[string]string, error) {
	rows, err := s.Pool.Query(ctx, `SELECT updates FROM ref_log WHERE repo_id = $1 AND generation <= $2 ORDER BY generation`,
		int64(repo), int64(gen))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	refs := map[string]string{}
	n := 0
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		ups, err := reflog.Decode(raw)
		if err != nil {
			return nil, err
		}
		for _, u := range reflog.Refs(ups) {
			if u.New == "" {
				delete(refs, u.Name)
			} else {
				refs[u.Name] = u.New
			}
		}
		n++
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if int64(n) != int64(gen) {
		return nil, fmt.Errorf("store: ref_log of repo %d has %d entries up to generation %d", repo, n, gen)
	}
	return refs, nil
}

// CurrentRefs implements reconciler.RestoreStore.
func (s ReconcilerStore) CurrentRefs(ctx context.Context, repo transport.RepoID) (transport.Generation, map[string]string, error) {
	var gen int64
	refs := map[string]string{}
	err := pgx.BeginTxFunc(ctx, s.Pool, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `SELECT generation FROM repos WHERE id = $1`, int64(repo)).Scan(&gen); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `SELECT name, target FROM refs WHERE repo_id = $1`, int64(repo))
		if err != nil {
			return err
		}
		var (
			name   string
			target []byte
		)
		_, err = pgx.ForEachRow(rows, []any{&name, &target}, func() error {
			refs[name] = hex.EncodeToString(target)
			return nil
		})
		return err
	})
	return transport.Generation(gen), refs, err
}

// CurrentReplicas implements reconciler.RestoreStore; a negative gen matches any.
func (s ReconcilerStore) CurrentReplicas(ctx context.Context, repo transport.RepoID, gen transport.Generation, alive time.Duration) ([]transport.NodeID, int, error) {
	var q *int16
	if err := s.Pool.QueryRow(ctx, `SELECT write_quorum FROM repos WHERE id = $1`, int64(repo)).Scan(&q); err != nil {
		return nil, 0, err
	}
	rows, err := s.Pool.Query(ctx, `SELECT rp.node_id FROM replicas rp
		  JOIN nodes n ON n.id = rp.node_id AND n.state = 'active' AND n.last_heartbeat > now() - $3::bigint * interval '1 microsecond'
		 WHERE rp.repo_id = $1 AND rp.state = 'healthy' AND ($2::bigint < 0 OR rp.applied_generation = $2)
		 ORDER BY rp.node_id`, int64(repo), int64(gen), alive.Microseconds())
	if err != nil {
		return nil, 0, err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	out := make([]transport.NodeID, len(ids))
	for i, id := range ids {
		out[i] = transport.NodeID(id)
	}
	quorum := 0
	if q != nil {
		quorum = int(*q)
	}
	return out, quorum, err
}

// ClaimRestore implements reconciler.RestoreStore.
func (s ReconcilerStore) ClaimRestore(ctx context.Context, now time.Time, lease time.Duration) (*reconciler.RestoreJob, error) {
	var (
		j          reconciler.RestoreJob
		repo, gen  int64
		attempts32 int32
	)
	err := s.Pool.QueryRow(ctx, `UPDATE restore_jobs j SET state = 'running', started_at = $1, attempts = j.attempts + 1
		  FROM repos r
		 WHERE r.id = j.repo_id AND j.id = (
		   SELECT id FROM restore_jobs
		    WHERE state = 'pending' OR (state = 'running' AND started_at <= $1::timestamptz - $2::bigint * interval '1 microsecond')
		    ORDER BY created_at, id LIMIT 1 FOR UPDATE SKIP LOCKED)
		RETURNING j.id, j.repo_id, j.org_id, r.object_format, j.backup_generation, j.prune_newer_refs, j.rebuild, j.requested_by, j.attempts`,
		now, lease.Microseconds()).Scan(&j.ID, &repo, &j.Org, &j.ObjectFormat, &gen, &j.PruneNewerRefs, &j.Rebuild, &j.RequestedBy, &attempts32)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	j.Repo, j.BackupGeneration, j.Attempts = transport.RepoID(repo), transport.Generation(gen), int(attempts32)
	return &j, err
}

// FinishRestore implements reconciler.RestoreStore.
func (s ReconcilerStore) FinishRestore(ctx context.Context, j *reconciler.RestoreJob, gen transport.Generation) error {
	_, err := s.Pool.Exec(ctx, `UPDATE restore_jobs SET state = 'done', result_generation = $2, error = NULL, finished_at = now()
		WHERE id = $1`, j.ID, int64(gen))
	return err
}

// FailRestore implements reconciler.RestoreStore.
func (s ReconcilerStore) FailRestore(ctx context.Context, j *reconciler.RestoreJob, retry bool, cause error) error {
	if retry {
		_, err := s.Pool.Exec(ctx, `UPDATE restore_jobs SET state = 'pending', started_at = NULL, error = $2 WHERE id = $1`, j.ID, cause.Error())
		return err
	}
	_, err := s.Pool.Exec(ctx, `UPDATE restore_jobs SET state = 'failed', error = $2, finished_at = now() WHERE id = $1`, j.ID, cause.Error())
	return err
}

// BeginRestoreTxn implements reconciler.RestoreStore.
func (s ReconcilerStore) BeginRestoreTxn(ctx context.Context, j *reconciler.RestoreJob, tx transport.TxID, base transport.Generation) error {
	_, err := s.Pool.Exec(ctx, `INSERT INTO txns (id, repo_id, org_id, router_id, state, base_generation)
		VALUES ($1, $2, $3, 'reconciler', 'preparing', $4)`, uuidString(tx), int64(j.Repo), j.Org, int64(base))
	return err
}

// MarkRestorePromoted implements reconciler.RestoreStore.
func (s ReconcilerStore) MarkRestorePromoted(ctx context.Context, tx transport.TxID, nodes []transport.NodeID) error {
	names := make([]string, len(nodes))
	for i, n := range nodes {
		names[i] = string(n)
	}
	_, err := s.Pool.Exec(ctx, `UPDATE txns SET state = 'promoted', promoted_nodes = $2 WHERE id = $1 AND state = 'preparing'`,
		uuidString(tx), names)
	return err
}

// AbortRestoreTxn implements reconciler.RestoreStore.
func (s ReconcilerStore) AbortRestoreTxn(ctx context.Context, tx transport.TxID) error {
	_, err := s.Pool.Exec(ctx, `UPDATE txns SET state = 'aborted', finished_at = now() WHERE id = $1 AND finished_at IS NULL`, uuidString(tx))
	return err
}

// CommitRestore implements reconciler.RestoreStore: the same commit a push makes (ref CAS, a
// new generation, ref_log, the txn committed), all or nothing, under system:restore. The
// repo's secret-scan baseline is dropped, so the restored history is scanned again.
func (s ReconcilerStore) CommitRestore(ctx context.Context, j *reconciler.RestoreJob, tx transport.TxID, changes []reconciler.RefChange) (transport.Generation, error) {
	var gen int64
	err := pgx.BeginFunc(ctx, s.Pool, func(t pgx.Tx) error {
		if err := t.QueryRow(ctx, `SELECT generation FROM repos WHERE id = $1 FOR UPDATE`, int64(j.Repo)).Scan(&gen); err != nil {
			return err
		}
		ups := make([]reflog.Update, 0, len(changes))
		for _, c := range changes {
			oldID, err := hex.DecodeString(c.Old)
			if err != nil {
				return err
			}
			newID, err := hex.DecodeString(c.New)
			if err != nil {
				return err
			}
			var sql string
			var args []any
			switch {
			case c.Old == "":
				sql, args = `INSERT INTO refs (repo_id, org_id, name, target) VALUES ($1, $2, $3, $4) ON CONFLICT DO NOTHING`,
					[]any{int64(j.Repo), j.Org, c.Name, newID}
			case c.New == "":
				sql, args = `DELETE FROM refs WHERE repo_id = $1 AND name = $2 AND target = $3`, []any{int64(j.Repo), c.Name, oldID}
			default:
				sql, args = `UPDATE refs SET target = $3 WHERE repo_id = $1 AND name = $2 AND target = $4`,
					[]any{int64(j.Repo), c.Name, newID, oldID}
			}
			tag, err := t.Exec(ctx, sql, args...)
			if err != nil {
				return err
			}
			if tag.RowsAffected() != 1 {
				return fmt.Errorf("%w: %s", reconciler.ErrRefsMoved, c.Name)
			}
			ups = append(ups, reflog.Update{Name: c.Name, Old: c.Old, New: c.New})
		}
		if err := t.QueryRow(ctx, `UPDATE repos SET generation = generation + 1 WHERE id = $1 RETURNING generation`, int64(j.Repo)).Scan(&gen); err != nil {
			return err
		}
		enc, err := reflog.Encode(ups)
		if err != nil {
			return err
		}
		if _, err := t.Exec(ctx, `INSERT INTO ref_log (repo_id, org_id, generation, txid, updates, principal_id, credential_id, auth_method)
			VALUES ($1, $2, $3, $4, $5, $6, NULL, 'restore')`, int64(j.Repo), j.Org, gen, uuidString(tx), enc, RestorePrincipal); err != nil {
			return err
		}
		tag, err := t.Exec(ctx, `UPDATE txns SET state = 'committed', commit_generation = $2, finished_at = now()
			WHERE id = $1 AND state = 'promoted'`, uuidString(tx), gen)
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			return fmt.Errorf("store: restore txn %s is not promoted", tx)
		}
		if _, err := t.Exec(ctx, `DELETE FROM secret_scan_baselines WHERE repo_id = $1`, int64(j.Repo)); err != nil {
			return err
		}
		if j.Rebuild {
			// The rebuilt replicas are on disk again; their nodes' next check would clear
			// lost_at too, but the alert should clear with the commit.
			if _, err := t.Exec(ctx, `UPDATE replicas SET lost_at = NULL FROM txns x
				WHERE x.id = $2 AND replicas.repo_id = $1 AND replicas.node_id = ANY(x.promoted_nodes)`,
				int64(j.Repo), uuidString(tx)); err != nil {
				return err
			}
		}
		target, err := json.Marshal(map[string]int64{"repo_id": int64(j.Repo), "backup_generation": int64(j.BackupGeneration),
			"generation": gen, "restore_job": j.ID})
		if err != nil {
			return err
		}
		_, err = t.Exec(ctx, `INSERT INTO audit_log (org_id, actor_id, action, target) VALUES ($1, $2, 'repo.restore', $3)`,
			j.Org, RestorePrincipal, target)
		return err
	})
	return transport.Generation(gen), err
}

// DueRestoreTests implements reconciler.RestoreStore: pct percent of the repos with a backup
// (at least minN), each the repo's latest backup, never verified or verified longest ago,
// skipping repos verified within every.
func (s ReconcilerStore) DueRestoreTests(ctx context.Context, now time.Time, every time.Duration, pct float64, minN int) ([]reconciler.RestoreTest, error) {
	rows, err := s.Pool.Query(ctx, `WITH latest AS (
		  SELECT DISTINCT ON (b.repo_id) b.repo_id, b.org_id, b.generation, b.kind, b.wrapped_dek, b.kek_version, b.verified_at,
		         coalesce(b.aad_org_id, 0) AS aad_org_id
		    FROM backups b JOIN repos r ON r.id = b.repo_id AND r.deleted_at IS NULL
		   ORDER BY b.repo_id, b.generation DESC, b.kind = 'full' DESC),
		lastok AS (SELECT repo_id, max(verified_at) AS at FROM backups GROUP BY repo_id)
		SELECT l.repo_id, l.org_id, l.generation, l.kind, l.wrapped_dek, l.kek_version, r.object_format, l.aad_org_id
		  FROM latest l JOIN repos r ON r.id = l.repo_id JOIN lastok o ON o.repo_id = l.repo_id
		 WHERE l.verified_at IS NULL AND (o.at IS NULL OR o.at <= $1::timestamptz - $2::bigint * interval '1 microsecond')
		 ORDER BY o.at NULLS FIRST, l.repo_id
		 LIMIT greatest($4, ceil((SELECT count(DISTINCT repo_id) FROM backups) * $3 / 100.0))::int`,
		now, every.Microseconds(), pct, minN)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (reconciler.RestoreTest, error) {
		var (
			t         reconciler.RestoreTest
			repo, gen int64
			ver       int32
		)
		err := r.Scan(&repo, &t.Org, &gen, &t.Kind, &t.WrappedDEK, &ver, &t.ObjectFormat, &t.AADOrg)
		t.Repo, t.Generation, t.KEKVersion = transport.RepoID(repo), transport.Generation(gen), int(ver)
		return t, err
	})
}

// MarkVerified implements reconciler.RestoreStore.
func (s ReconcilerStore) MarkVerified(ctx context.Context, b reconciler.Backup, now time.Time) error {
	_, err := s.Pool.Exec(ctx, `UPDATE backups SET verified_at = $4 WHERE repo_id = $1 AND generation = $2 AND kind = $3`,
		int64(b.Repo), int64(b.Generation), b.Kind, now)
	return err
}

// RestorePlan is what gitdb-admin restore shows before it asks the reconciler to go ahead.
type RestorePlan struct {
	Repo             transport.RepoID
	Org              int64
	Generation       transport.Generation // the repo's now
	Target           transport.Generation // asked for
	BackupGeneration transport.Generation // the latest backup at or below Target
	BackupTaken      time.Time
	Changes          []reconciler.RefChange
	Newer            []string // refs that exist now but not at the backup
}

// ErrNoBackup means the repo has no backup at or below the generation asked for.
var ErrNoBackup = errors.New("no backup at or before that point")

// GenerationAt returns the repo's generation at t: the last ref_log entry committed by then.
func (s ReconcilerStore) GenerationAt(ctx context.Context, repo transport.RepoID, t time.Time) (transport.Generation, error) {
	var g int64
	err := s.Pool.QueryRow(ctx, `SELECT coalesce(max(generation), 0) FROM ref_log WHERE repo_id = $1 AND committed_at <= $2`,
		int64(repo), t).Scan(&g)
	return transport.Generation(g), err
}

// FindRepo resolves "<org>/<repo>" or a numeric id to a live repo.
func (s ReconcilerStore) FindRepo(ctx context.Context, ref string) (transport.RepoID, error) {
	var id int64
	err := s.Pool.QueryRow(ctx, `SELECT id FROM repos WHERE deleted_at IS NULL AND (path = $1 OR id::text = $1)`, ref).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, fmt.Errorf("no repo %q", ref)
	}
	return transport.RepoID(id), err
}

// PlanRestore works out a restore of repo to target (0: now). prune deletes newer refs.
func (s ReconcilerStore) PlanRestore(ctx context.Context, repo transport.RepoID, target transport.Generation, prune bool) (RestorePlan, error) {
	p := RestorePlan{Repo: repo}
	var gen int64
	if err := s.Pool.QueryRow(ctx, `SELECT org_id, generation FROM repos WHERE id = $1`, int64(repo)).Scan(&p.Org, &gen); err != nil {
		return p, err
	}
	p.Generation = transport.Generation(gen)
	if target <= 0 || target > p.Generation {
		target = p.Generation
	}
	p.Target = target
	var b *int64
	var taken *time.Time
	if err := s.Pool.QueryRow(ctx, `SELECT generation, created_at FROM backups WHERE repo_id = $1 AND generation <= $2
		ORDER BY generation DESC, kind = 'full' DESC LIMIT 1`, int64(repo), int64(target)).Scan(&b, &taken); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return p, err
	}
	if b == nil {
		return p, fmt.Errorf("%w (generation %d)", ErrNoBackup, target)
	}
	p.BackupGeneration, p.BackupTaken = transport.Generation(*b), *taken
	want, err := s.RefsAt(ctx, repo, p.BackupGeneration)
	if err != nil {
		return p, err
	}
	_, cur, err := s.CurrentRefs(ctx, repo)
	if err != nil {
		return p, err
	}
	p.Changes, p.Newer = reconciler.PlanRestore(want, cur, prune)
	return p, nil
}

// ErrRestorePending means the repo already has a restore pending or running.
var ErrRestorePending = errors.New("a restore of this repo is already pending")

// RequestRestore queues the restore for the reconciler and returns the job id. rebuild
// restores a repo whose replicas are all lost.
func (s ReconcilerStore) RequestRestore(ctx context.Context, p RestorePlan, prune, rebuild bool, by string) (int64, error) {
	var id int64
	err := s.Pool.QueryRow(ctx, `INSERT INTO restore_jobs (repo_id, org_id, backup_generation, prune_newer_refs, rebuild, requested_by)
		VALUES ($1, $2, $3, $4, $5, $6) RETURNING id`, int64(p.Repo), p.Org, int64(p.BackupGeneration), prune, rebuild, by).Scan(&id)
	var pe *pgconn.PgError
	if errors.As(err, &pe) && pe.Code == "23505" {
		return 0, ErrRestorePending
	}
	return id, err
}

// RestoreStatus is a restore job's state.
type RestoreStatus struct {
	State      string // pending, running, done or failed
	Generation transport.Generation
	Error      string
	Attempts   int
}

// RestoreJobStatus reads a restore job.
func (s ReconcilerStore) RestoreJobStatus(ctx context.Context, id int64) (RestoreStatus, error) {
	var (
		st       RestoreStatus
		gen      *int64
		msg      *string
		attempts int32
	)
	err := s.Pool.QueryRow(ctx, `SELECT state, result_generation, error, attempts FROM restore_jobs WHERE id = $1`, id).Scan(&st.State, &gen, &msg, &attempts)
	if gen != nil {
		st.Generation = transport.Generation(*gen)
	}
	if msg != nil {
		st.Error = *msg
	}
	st.Attempts = int(attempts)
	return st, err
}

// CommitResync commits generation expect+1 naming refs at PostgreSQL's own values (old = new;
// a ref PostgreSQL doesn't have is named with neither), under system:restore (M4.B3). It
// changes no ref here. It exists for after a point-in-time recovery: replicas still hold refs
// from the history that was lost, and a replica at the new generation must have exactly
// these refs, so Apply refuses on the diverged ones and the heal loop converges them to
// PostgreSQL's. The generation moves forward, never back (I4). ErrRefsMoved if the repo is no
// longer at expect.
func (s ReconcilerStore) CommitResync(ctx context.Context, repo transport.RepoID, expect transport.Generation, names []string) (transport.Generation, error) {
	var gen int64
	err := pgx.BeginFunc(ctx, s.Pool, func(t pgx.Tx) error {
		var org int64
		if err := t.QueryRow(ctx, `SELECT generation, org_id FROM repos WHERE id = $1 FOR UPDATE`, int64(repo)).Scan(&gen, &org); err != nil {
			return err
		}
		if gen != int64(expect) {
			return fmt.Errorf("%w: repo %d is at generation %d, not %d", reconciler.ErrRefsMoved, repo, gen, expect)
		}
		ups := make([]reflog.Update, 0, len(names))
		for _, name := range names {
			var target []byte
			err := t.QueryRow(ctx, `SELECT target FROM refs WHERE repo_id = $1 AND name = $2`, int64(repo), name).Scan(&target)
			switch {
			case errors.Is(err, pgx.ErrNoRows):
				ups = append(ups, reflog.Update{Name: name})
			case err != nil:
				return err
			default:
				h := hex.EncodeToString(target)
				ups = append(ups, reflog.Update{Name: name, Old: h, New: h})
			}
		}
		if err := t.QueryRow(ctx, `UPDATE repos SET generation = generation + 1 WHERE id = $1 RETURNING generation`, int64(repo)).Scan(&gen); err != nil {
			return err
		}
		enc, err := reflog.Encode(ups)
		if err != nil {
			return err
		}
		var tx transport.TxID
		if _, err := rand.Read(tx[:]); err != nil {
			return err
		}
		tx[6], tx[8] = tx[6]&0x0f|0x40, tx[8]&0x3f|0x80
		if _, err := t.Exec(ctx, `INSERT INTO ref_log (repo_id, org_id, generation, txid, updates, principal_id, credential_id, auth_method)
			VALUES ($1, $2, $3, $4, $5, $6, NULL, 'restore')`, int64(repo), org, gen, uuidString(tx), enc, RestorePrincipal); err != nil {
			return err
		}
		target, err := json.Marshal(map[string]int64{"repo_id": int64(repo), "generation": gen, "refs": int64(len(names))})
		if err != nil {
			return err
		}
		_, err = t.Exec(ctx, `INSERT INTO audit_log (org_id, actor_id, action, target) VALUES ($1, $2, 'repo.pitr_resync', $3)`,
			org, RestorePrincipal, target)
		return err
	})
	return transport.Generation(gen), err
}
