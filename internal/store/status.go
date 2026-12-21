package store

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/hyperspike/gitdb/internal/reconciler"
	"github.com/hyperspike/gitdb/internal/transport"
)

// ClusterStatus implements reconciler.StatusStore. Ages are in PostgreSQL's clock, as
// heartbeats and commit times are.
func (s ReconcilerStore) ClusterStatus(ctx context.Context, quorum int, alive, maintEvery time.Duration) (reconciler.ClusterStatus, error) {
	var (
		st         reconciler.ClusterStatus
		below, due int64
		lost, one  int64
		grace, prg int64
		behindSecs float64
	)
	err := s.Pool.QueryRow(ctx, `SELECT
		  (SELECT count(*) FROM repos p
		    WHERE p.deleted_at IS NULL AND p.generation > 0 AND p.tier = 'hot'
		      AND (SELECT count(*) FROM replicas rp
		             JOIN nodes n ON n.id = rp.node_id AND n.state = 'active'
		                  AND n.last_heartbeat > now() - $2::bigint * interval '1 microsecond'
		            WHERE rp.repo_id = p.id AND rp.state = 'healthy') < $1),
		  (SELECT coalesce(extract(epoch FROM now() - min(rl.committed_at)), 0)::float8
		     FROM replicas rp JOIN repos p ON p.id = rp.repo_id AND p.deleted_at IS NULL
		     JOIN ref_log rl ON rl.repo_id = rp.repo_id AND rl.generation = rp.applied_generation + 1
		    WHERE rp.state <> 'removing' AND rp.applied_generation < p.generation),
		  (SELECT count(*) FROM replicas rp JOIN repos p ON p.id = rp.repo_id AND p.deleted_at IS NULL
		     JOIN nodes n ON n.id = rp.node_id AND n.state = 'active'
		    WHERE rp.state = 'healthy' AND rp.applied_generation > 0
		      AND rp.maintained_at <= now() - $3::bigint * interval '1 microsecond'),
		  (SELECT count(*) FROM repos p
		    WHERE p.deleted_at IS NULL AND p.generation > 0 AND p.tier = 'hot'
		      AND NOT EXISTS (SELECT 1 FROM replicas rp JOIN nodes n ON n.id = rp.node_id AND n.state <> 'dead'
		                       WHERE rp.repo_id = p.id AND rp.state = 'healthy' AND rp.lost_at IS NULL)),
		  (SELECT count(*) FROM repos p
		    WHERE p.deleted_at IS NULL AND p.generation > 0 AND p.tier = 'hot'
		      AND (SELECT count(*) FROM replicas rp
		            WHERE rp.repo_id = p.id AND rp.state = 'healthy' AND rp.lost_at IS NULL) = 1),
		  (SELECT count(*) FROM repos p
		    WHERE p.deleted_at IS NOT NULL AND p.purge_started_at IS NULL AND NOT p.purge_now),
		  (SELECT count(*) FROM repos p
		    WHERE p.deleted_at IS NOT NULL AND (p.purge_now OR p.purge_started_at IS NOT NULL)
		      AND EXISTS (SELECT 1 FROM replicas rp JOIN nodes n ON n.id = rp.node_id AND n.state <> 'dead'
		                   WHERE rp.repo_id = p.id))`,
		quorum, alive.Microseconds(), maintEvery.Microseconds()).Scan(&below, &behindSecs, &due, &lost, &one, &grace, &prg)
	if err != nil {
		return st, err
	}
	st.BelowQuorum, st.MaintenanceDue, st.Lost, st.SingleReplica = int(below), int(due), int(lost), int(one)
	st.DeletedInGrace, st.DeletedPurging = int(grace), int(prg)
	st.BehindMaxAge = time.Duration(behindSecs * float64(time.Second))
	if st.SharedHost, st.ZoneShort, err = s.misplaced(ctx); err != nil {
		return st, err
	}

	rows, err := s.Pool.Query(ctx, `SELECT id, state, extract(epoch FROM now() - last_heartbeat)::float8 FROM nodes ORDER BY id`)
	if err != nil {
		return st, err
	}
	st.Nodes, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (reconciler.NodeStatus, error) {
		var (
			n    reconciler.NodeStatus
			id   string
			secs float64
		)
		err := r.Scan(&id, &n.State, &secs)
		n.ID, n.HeartbeatAge = transport.NodeID(id), time.Duration(secs*float64(time.Second))
		return n, err
	})
	if err != nil {
		return st, err
	}
	rows, err = s.Pool.Query(ctx, `SELECT state, count(*) FROM secret_findings GROUP BY state`)
	if err != nil {
		return st, err
	}
	st.Findings = map[string]int{}
	var (
		state string
		n     int64
	)
	_, err = pgx.ForEachRow(rows, []any{&state, &n}, func() error {
		st.Findings[state] = int(n)
		return nil
	})
	if err != nil {
		return st, err
	}
	var (
		archiving bool
		failed    int64
		ageSecs   float64
	)
	err = s.Pool.QueryRow(ctx, `SELECT current_setting('archive_mode') <> 'off', failed_count,
		  coalesce(extract(epoch FROM now() - last_archived_time), -1)::float8
		FROM pg_stat_archiver`).Scan(&archiving, &failed, &ageSecs)
	if err != nil {
		return st, err
	}
	if archiving {
		st.Archive = &reconciler.WALArchive{Failed: failed, Age: time.Duration(ageSecs * float64(time.Second))}
		if ageSecs < 0 {
			st.Archive.Age = -1
		}
	}
	// replay_lag is NULL once a standby has caught up and gone idle: that is no lag. The
	// LSN columns are NULL to a login without pg_read_all_stats.
	rows, err = s.Pool.Query(ctx, `SELECT coalesce(application_name, client_addr::text, pid::text),
		  replay_lsn IS NOT NULL,
		  coalesce(extract(epoch FROM replay_lag), 0)::float8,
		  CASE WHEN replay_lsn IS NULL OR pg_is_in_recovery() THEN 0
		       ELSE pg_wal_lsn_diff(pg_current_wal_lsn(), replay_lsn)::bigint END
		FROM pg_stat_replication ORDER BY 1`)
	if err != nil {
		return st, err
	}
	st.Standbys, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (reconciler.Standby, error) {
		var (
			sb   reconciler.Standby
			secs float64
		)
		err := r.Scan(&sb.Name, &sb.Visible, &secs, &sb.LagBytes)
		sb.Lag = time.Duration(secs * float64(time.Second))
		return sb, err
	})
	return st, err
}

// misplaced counts live repos whose replicas on active nodes share a host, and those spanning
// fewer zones than min(replicas, zones with an active node). With every active node on a host
// of its own and one zone at most, both are 0 without looking at a replica.
func (s ReconcilerStore) misplaced(ctx context.Context) (host, zone int, err error) {
	var shared bool
	if err := s.Pool.QueryRow(ctx, `SELECT count(DISTINCT `+hostKey+`) < count(*) OR count(DISTINCT n.zone) > 1
		FROM nodes n WHERE n.state = 'active'`).Scan(&shared); err != nil || !shared {
		return 0, 0, err
	}
	var h, z int64
	err = s.Pool.QueryRow(ctx, `
		WITH nzones AS (SELECT count(DISTINCT zone) AS n FROM nodes WHERE state = 'active'),
		spread AS (
		  SELECT count(*) AS c, count(DISTINCT `+hostKey+`) AS hosts, count(DISTINCT n.zone) AS zones
		    FROM replicas r JOIN nodes n ON n.id = r.node_id AND n.state = 'active'
		    JOIN repos p ON p.id = r.repo_id AND p.deleted_at IS NULL
		   WHERE r.state <> 'removing'
		   GROUP BY r.repo_id)
		SELECT count(*) FILTER (WHERE s.hosts < s.c), count(*) FILTER (WHERE s.zones < least(s.c, z.n))
		  FROM spread s, nzones z`).Scan(&h, &z)
	return int(h), int(z), err
}
