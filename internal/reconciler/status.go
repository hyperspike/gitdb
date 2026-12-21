package reconciler

import (
	"context"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/hyperspike/gitdb/internal/transport"
)

// ClusterStatus is the health PostgreSQL shows, for the alerts of M4.O1.
type ClusterStatus struct {
	// BelowQuorum counts live repos with fewer healthy replicas on live active nodes than
	// the write quorum: their next push fails.
	BelowQuorum int
	// Lost counts live repos with no healthy replica left that isn't stamped lost (missing
	// from its node's disk) or on a dead node: only the backups hold them (restore --rebuild).
	Lost int
	// SingleReplica counts live repos with exactly one healthy replica: one disk holds them,
	// so losing it loses every push since their last backup. Expected in single-node mode
	// (M5.S1); in a larger cluster, a repo created with replication_factor 1.
	SingleReplica int
	// BehindMaxAge is how long the longest-lagging replica has been behind: the age of the
	// first commit it hasn't applied.
	BehindMaxAge time.Duration
	// MaintenanceDue counts replicas whose weekly maintenance is overdue.
	MaintenanceDue int
	// SharedHost counts live repos with two replicas on one host, and ZoneShort those spanning
	// fewer zones than they could (design §7, "Placement"). The reconciler moves them when it
	// can; what stays counted needs more hosts or zones.
	SharedHost, ZoneShort int
	// DeletedInGrace counts deleted repos inside delete_grace, whole and restorable (M6.D1).
	// DeletedPurging counts deleted repos whose purge is due or started and that still have
	// replicas on nodes that aren't dead: the purge loop retries them each pass, so one that
	// stays counted is stuck on a node.
	DeletedInGrace, DeletedPurging int
	// Nodes is every node with its state and heartbeat age.
	Nodes []NodeStatus
	// Findings counts secret findings by state.
	Findings map[string]int
	// Standbys are the primary's streaming replicas. Lag is unknown (Visible false) unless
	// the reconciler's login is in pg_read_all_stats.
	Standbys []Standby
	// Archive is WAL archiving's state, from pg_stat_archiver; nil with archive_mode off.
	Archive *WALArchive
}

// WALArchive is the PITR input's health (M4.B3).
type WALArchive struct {
	Failed int64         // archive_command failures since the stats were reset
	Age    time.Duration // since the last segment was archived; -1 if none ever was
}

// Standby is one row of pg_stat_replication.
type Standby struct {
	Name     string
	Visible  bool
	Lag      time.Duration
	LagBytes int64
}

// NodeStatus is one node's row.
type NodeStatus struct {
	ID           transport.NodeID
	State        string
	HeartbeatAge time.Duration
}

// StatusStore reads ClusterStatus.
type StatusStore interface {
	ClusterStatus(ctx context.Context, quorum int, alive, maintEvery time.Duration) (ClusterStatus, error)
}

type statusMetrics struct {
	belowQuorum, lost, behindAge, maintDue *prometheus.GaugeVec
	singleReplica, deletedPending          *prometheus.GaugeVec
	misplaced                              *prometheus.GaugeVec
	heartbeat, nodes, findings             *prometheus.GaugeVec
	standbys, pgLag, pgLagBytes            *prometheus.GaugeVec
	archiveAge, archiveFailed              *prometheus.GaugeVec
}

func newStatusMetrics() statusMetrics {
	g := func(name, help string, labels ...string) *prometheus.GaugeVec {
		return prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: name, Help: help}, labels)
	}
	return statusMetrics{
		belowQuorum: g("gitdb_repos_below_quorum", "Repos with fewer healthy replicas on live nodes than the write quorum: pushes to them fail."),
		lost:        g("gitdb_repos_lost", "Repos with no healthy replica left that is on disk and on a node that isn't dead: only backups hold them."),
		singleReplica: g("gitdb_single_replica_repos",
			"Repos with exactly one healthy replica: one disk loss loses their pushes since the last backup (M5.S1)."),
		deletedPending: g("gitdb_repos_deleted_pending",
			"Deleted repos whose replicas are still kept: inside delete_grace (state=grace), or due for purging and not yet purged (state=purging).", "state"),
		behindAge: g("gitdb_replicas_behind_max_age_seconds", "How long the longest-lagging replica has been behind (since the first commit it hasn't applied)."),
		maintDue:  g("gitdb_maintenance_due_replicas", "Replicas whose weekly maintenance is overdue: the maintenance queue depth."),
		misplaced: g("gitdb_repos_misplaced",
			"Repos with two replicas on one host (domain=host), or spanning fewer zones than they could (domain=zone).", "domain"),
		heartbeat:  g("gitdb_node_heartbeat_age_seconds", "Seconds since each node's last heartbeat.", "node_id"),
		nodes:      g("gitdb_nodes", "Nodes by state.", "state"),
		findings:   g("gitdb_secret_findings", "Secret findings by state (design §11.9).", "state"),
		standbys:   g("gitdb_pg_standbys", "Streaming standbys attached to the PostgreSQL primary."),
		pgLag:      g("gitdb_pg_replication_lag_seconds", "Replay lag of each standby (needs pg_read_all_stats).", "standby"),
		pgLagBytes: g("gitdb_pg_replication_lag_bytes", "WAL bytes each standby has yet to replay (needs pg_read_all_stats).", "standby"),
		archiveAge: g("gitdb_pg_wal_archive_age_seconds",
			"Seconds since PostgreSQL last archived a WAL segment (absent with archive_mode off): the PITR alert."),
		archiveFailed: g("gitdb_pg_wal_archive_failed_count", "archive_command failures since PostgreSQL's stats were reset."),
	}
}

func (s statusMetrics) collectors() []prometheus.Collector {
	return []prometheus.Collector{s.belowQuorum, s.lost, s.singleReplica, s.deletedPending, s.behindAge, s.maintDue, s.misplaced, s.heartbeat, s.nodes, s.findings,
		s.standbys, s.pgLag, s.pgLagBytes, s.archiveAge, s.archiveFailed}
}

// Status refreshes the cluster-health gauges from PostgreSQL.
func (r *Reconciler) Status(ctx context.Context) error {
	every := r.cfg.MaintenanceEvery
	if every <= 0 {
		every = 7 * 24 * time.Hour
	}
	st, err := r.cfg.Store.ClusterStatus(ctx, r.cfg.Quorum, r.cfg.HeartbeatTTL, every)
	if err != nil {
		return err
	}
	m := r.m.status
	m.belowQuorum.WithLabelValues().Set(float64(st.BelowQuorum))
	m.lost.WithLabelValues().Set(float64(st.Lost))
	m.singleReplica.WithLabelValues().Set(float64(st.SingleReplica))
	m.deletedPending.WithLabelValues("grace").Set(float64(st.DeletedInGrace))
	m.deletedPending.WithLabelValues("purging").Set(float64(st.DeletedPurging))
	m.behindAge.WithLabelValues().Set(st.BehindMaxAge.Seconds())
	m.maintDue.WithLabelValues().Set(float64(st.MaintenanceDue))
	m.misplaced.WithLabelValues("host").Set(float64(st.SharedHost))
	m.misplaced.WithLabelValues("zone").Set(float64(st.ZoneShort))
	m.heartbeat.Reset()
	states := map[string]int{"active": 0, "draining": 0, "dead": 0}
	for _, n := range st.Nodes {
		states[n.State]++
		if n.State != "dead" {
			m.heartbeat.WithLabelValues(string(n.ID)).Set(n.HeartbeatAge.Seconds())
		}
	}
	for s, n := range states {
		m.nodes.WithLabelValues(s).Set(float64(n))
	}
	for _, s := range []string{"blocked", "bypassed", "open", "resolved", "false_positive", "used_in_tests", "revoked"} {
		m.findings.WithLabelValues(s).Set(float64(st.Findings[s]))
	}
	m.standbys.WithLabelValues().Set(float64(len(st.Standbys)))
	m.archiveAge.Reset()
	m.archiveFailed.Reset()
	if a := st.Archive; a != nil {
		m.archiveFailed.WithLabelValues().Set(float64(a.Failed))
		if a.Age >= 0 {
			m.archiveAge.WithLabelValues().Set(a.Age.Seconds())
		}
	}
	m.pgLag.Reset()
	m.pgLagBytes.Reset()
	for _, sb := range st.Standbys {
		if sb.Visible {
			m.pgLag.WithLabelValues(sb.Name).Set(sb.Lag.Seconds())
			m.pgLagBytes.WithLabelValues(sb.Name).Set(float64(sb.LagBytes))
		}
	}
	return nil
}
