package reconciler

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/jonboulle/clockwork"
	"github.com/prometheus/client_golang/prometheus"

	"github.com/hyperspike/gitdb/internal/keys"
	"github.com/hyperspike/gitdb/internal/objstore"
	"github.com/hyperspike/gitdb/internal/transport"
)

// Store is the reconciler's view of PostgreSQL (design §7). Ages are measured against
// PostgreSQL's own now(), the clock that stamped the heartbeats and commits, so the reconciler
// host's clock skew doesn't matter.
type Store interface {
	// MarkDead marks dead every node not dead yet whose last heartbeat is older than age,
	// and returns their ids (design §7.1).
	MarkDead(ctx context.Context, age time.Duration) ([]string, error)
	// AbortStale marks aborted every txn still preparing or promoted that started more than
	// age ago, and returns how many (M2.C4).
	AbortStale(ctx context.Context, age time.Duration) (int64, error)
	// Lagging returns replicas to heal: healthy or healing, on a node that isn't dead and
	// whose heartbeat is younger than alive, behind their repo's generation for longer than
	// lag. Each comes with the repo's other replicas as sibling candidates. Repos below quorum
	// come first.
	Lagging(ctx context.Context, lag, alive time.Duration, quorum, limit int) ([]Lag, error)
	// AddReplacements adds a healing replica for repos with one on a dead or draining node
	// and fewer than rf on active nodes (M2.C3), spread over zones and hosts (design §7,
	// "Placement").
	AddReplacements(ctx context.Context, rf, quorum, perTarget int, alive time.Duration, limit int) ([]Placement, error)
	// AddMissingReplicas adds healing replicas, up to rf, for live repos with fewer than rf
	// on active nodes and none on a dead or draining node: repos created while fewer nodes
	// were up, or in single-node mode before nodes were added (M5.S1).
	AddMissingReplicas(ctx context.Context, rf, perTarget int, alive time.Duration, limit int) ([]Placement, error)
	// AddSpreadMoves adds a healing replica for repos whose replicas share a host, or span
	// fewer zones than they could, where a live node would spread them further.
	AddSpreadMoves(ctx context.Context, perTarget int, alive time.Duration, limit int) ([]Placement, error)
	// AddSpaceMoves adds a healing replica, on a node at or below the cluster's mean disk use,
	// for repos on nodes more than threshold above it; FinishSeed then gives up the replica
	// on the full node.
	AddSpaceMoves(ctx context.Context, threshold float64, perTarget int, alive time.Duration, limit int) ([]Placement, error)
	// FinishSeed flips a current healing replica to healthy and retires one replica: on a dead
	// or draining node, or else the worst-placed when the repo has more than rf. It reports
	// whether the replica was flipped.
	FinishSeed(ctx context.Context, repo transport.RepoID, node transport.NodeID, rf int) (bool, error)
	// RotateRouterKeys deletes expired router_keys and adds the next key when due (M2.C5).
	RotateRouterKeys(ctx context.Context, rotation, lead time.Duration,
		newKey func(context.Context) (string, []byte, error)) (bool, int64, error)
	// PruneGitAccess deletes up to limit git_access records older than age, oldest first, and
	// returns how many (M5.E2).
	PruneGitAccess(ctx context.Context, age time.Duration, limit int) (int64, error)
	ScanStore
	MaintStore
	PoolStore
	BackupStore
	RestoreStore
	ErasureStore
	TransferStore
	StatusStore
}

// Placement is a new healing replica.
type Placement struct {
	Repo transport.RepoID
	Node transport.NodeID
}

// Lag is one replica behind its repo.
type Lag struct {
	Repo     transport.RepoID
	Node     transport.NodeID
	State    string // healthy or healing
	Applied  transport.Generation
	Target   transport.Generation // repos.generation when read
	Siblings []Sibling
}

// Sibling is a candidate to fetch from: a healthy replica on a live node.
type Sibling struct {
	Node    transport.NodeID
	Applied transport.Generation
	Load    int32 // active_upload_packs + bulk_queue_depth
}

// Nodes gives the reconciler a client per node; *transport.Registry satisfies it.
type Nodes interface {
	Get(id transport.NodeID) (transport.NodeClient, error)
}

// Config configures a Reconciler.
type Config struct {
	Store      Store
	Nodes      Nodes
	Clock      clockwork.Clock
	Log        *slog.Logger
	Registerer prometheus.Registerer

	Quorum int
	// ReplicationFactor is the target replica count; ReplaceConcurrency bounds seeds in
	// flight per target node (replace_concurrency).
	ReplicationFactor, ReplaceConcurrency int
	// RebalanceThreshold is rebalance_threshold: how far above the mean share of disk used a
	// node must be for replicas to move off it. Zero turns space moves off.
	RebalanceThreshold float64
	HealAfter          time.Duration
	TxnTTL             time.Duration
	HeartbeatTTL       time.Duration
	DeadAfter          time.Duration
	// HealConcurrency bounds heals in flight; HealBatch bounds replicas per pass.
	HealConcurrency, HealBatch int
	// HealTimeout bounds one Heal call. Heal is a control RPC but may fetch a whole repo, so
	// it gets this deadline instead of control_rpc_timeout. Zero means 1h.
	HealTimeout time.Duration
	// KEK wraps new router_keys; nil disables the rotate-keys loop. SessionKeyRotation is
	// session_key_rotation; KeyLead is how long before signing a new key is published.
	KEK                keys.KEK
	SessionKeyRotation time.Duration
	KeyLead            time.Duration
	// RulesVersion is the secret scanner's rule set; repos are re-baselined when it changes.
	// Empty queues no baselines (the rescan of skipped pushes still runs).
	RulesVersion string
	// RescanInterval is how often the secret-scan queue is worked; 0 means 30s.
	RescanInterval time.Duration
	// ImportScanTimeout bounds the scan of one import's history; 0 means 12h.
	ImportScanTimeout time.Duration
	// MaintenanceEvery is how often each replica gets its cruft repack and prune (design
	// §8.1); 0 means weekly. MaintenanceTimeout bounds one run and is the lease that keeps a
	// repo's other replicas waiting; 0 means 2h.
	MaintenanceEvery, MaintenanceTimeout time.Duration
	// PoolSyncEvery is how often each pool replica fetches its members' refs (design §8.2);
	// 0 means 10m.
	PoolSyncEvery time.Duration
	// OrgKEKs is the per-org KEK store (design §11.8); nil turns backups off. BackupInterval
	// and BackupFullInterval are backup_interval and backup_full_interval (0: 1h, 7d);
	// BackupTimeout bounds one bundle and is its lease (0: 2h). KEKRotation is kek_rotation;
	// 0 turns rotation off.
	OrgKEKs                                           keys.OrgKEKs
	BackupInterval, BackupFullInterval, BackupTimeout time.Duration
	KEKRotation                                       time.Duration
	// BackupRetention is backup_retention: bundles no restore point inside it needs are
	// deleted (0: 30d).
	BackupRetention time.Duration
	// GitAccessRetention is git_access_retention: older git access records are deleted
	// (M5.E2; 0: 7d).
	GitAccessRetention time.Duration
	// DeleteGrace is delete_grace: a deleted repo's replicas are purged once it has been
	// deleted this long, or at once if its delete asked for that (M6.D1).
	DeleteGrace time.Duration
	// Objects is the bucket (read credentials), for restores and restore tests; nodes get
	// presigned URLs from it (M4.B2).
	Objects objstore.Store
	// ReadOnly says whether gitdb is read-only (migration 0046); the loops marked Changes
	// pause while it is. nil is never.
	ReadOnly func(ctx context.Context) (string, bool)
}

// Reconciler runs the loops of design §7. It holds no state between passes: every loop reads
// PostgreSQL afresh and is idempotent, so a new leader takes over with no handoff (M2.C1).
type Reconciler struct {
	cfg Config
	m   metrics
	// lastSpread is when Replace last looked for spread moves (spreadEvery).
	lastSpread time.Time
}

// spreadEvery bounds how often Replace looks for misplaced repos: the search aggregates every
// replica, and a move is never urgent.
const spreadEvery = time.Minute

type metrics struct {
	runs        *prometheus.CounterVec
	seconds     *prometheus.HistogramVec
	lastSuccess *prometheus.GaugeVec
	heals       *prometheus.CounterVec
	dead        prometheus.Counter
	aborted     prometheus.Counter
	behind      prometheus.Gauge
	placed      prometheus.Counter
	moved       *prometheus.CounterVec
	rescans     *prometheus.CounterVec
	findings    prometheus.Counter
	revoked     prometheus.Counter
	maint       *prometheus.CounterVec
	poolSyncs   *prometheus.CounterVec

	backups       *prometheus.CounterVec
	backupBytes   prometheus.Counter
	backupAge     prometheus.Gauge
	backupOverdue prometheus.Gauge
	kekRotations  prometheus.Counter
	transfers     *prometheus.CounterVec
	restores      *prometheus.CounterVec
	restoreTests  *prometheus.CounterVec
	erasures      *prometheus.CounterVec
	expired       prometheus.Counter
	gitAccess     prometheus.Counter
	swept         prometheus.Counter
	status        statusMetrics
	kekErrors     *prometheus.CounterVec
}

// New returns a Reconciler.
func New(cfg Config) *Reconciler {
	if cfg.Clock == nil {
		cfg.Clock = clockwork.NewRealClock()
	}
	if cfg.Log == nil {
		cfg.Log = slog.New(slog.DiscardHandler)
	}
	if cfg.Registerer == nil {
		cfg.Registerer = prometheus.NewRegistry()
	}
	if cfg.Quorum <= 0 {
		cfg.Quorum = 2
	}
	if cfg.ReplicationFactor <= 0 {
		cfg.ReplicationFactor = 3
	}
	if cfg.ReplaceConcurrency <= 0 {
		cfg.ReplaceConcurrency = 4
	}
	if cfg.HealConcurrency <= 0 {
		cfg.HealConcurrency = 16
	}
	if cfg.HealBatch <= 0 {
		cfg.HealBatch = 1000
	}
	if cfg.HealTimeout <= 0 {
		cfg.HealTimeout = time.Hour
	}
	if cfg.ImportScanTimeout <= 0 {
		cfg.ImportScanTimeout = 12 * time.Hour
	}
	f := cfg.Registerer
	m := metrics{
		runs: prometheus.NewCounterVec(prometheus.CounterOpts{Name: "gitdb_reconciler_loop_runs_total",
			Help: "Reconciler loop passes, by loop and result."}, []string{"loop", "result"}),
		seconds: prometheus.NewHistogramVec(prometheus.HistogramOpts{Name: "gitdb_reconciler_loop_seconds",
			Help: "Duration of one reconciler loop pass.", Buckets: prometheus.ExponentialBuckets(0.001, 2, 18)}, []string{"loop"}),
		lastSuccess: prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: "gitdb_reconciler_loop_last_success_timestamp_seconds",
			Help: "When each loop last finished a pass without error; lag is now minus this."}, []string{"loop"}),
		heals: prometheus.NewCounterVec(prometheus.CounterOpts{Name: "gitdb_reconciler_heals_total",
			Help: "Heal calls, by result."}, []string{"result"}),
		dead: prometheus.NewCounter(prometheus.CounterOpts{Name: "gitdb_reconciler_nodes_marked_dead_total",
			Help: "Nodes the reconciler marked dead."}),
		aborted: prometheus.NewCounter(prometheus.CounterOpts{Name: "gitdb_reconciler_txns_aborted_total",
			Help: "Stuck txns the reconciler marked aborted."}),
		behind: prometheus.NewGauge(prometheus.GaugeOpts{Name: "gitdb_replicas_behind",
			Help: "Replicas behind their repo's generation for longer than heal_after, at the last heal pass."}),
		placed: prometheus.NewCounter(prometheus.CounterOpts{Name: "gitdb_reconciler_replicas_placed_total",
			Help: "Replacement replicas the reconciler added (M2.C3)."}),
		moved: prometheus.NewCounterVec(prometheus.CounterOpts{Name: "gitdb_reconciler_replicas_moved_total",
			Help: "Replicas the reconciler added to move a repo, by reason: spread (over more hosts or zones), space (off a full node) (design §7, Placement), or replication (up to replication_factor, M5.S1)."},
			[]string{"reason"}),
		rescans: prometheus.NewCounterVec(prometheus.CounterOpts{Name: "gitdb_secret_rescans_total",
			Help: "Secret-scan queue jobs worked by the reconciler, by result (design §11.9)."}, []string{"result"}),
		findings: prometheus.NewCounter(prometheus.CounterOpts{Name: "gitdb_secret_rescan_findings_total",
			Help: "New open findings from the reconciler's secret rescans."}),
		revoked: prometheus.NewCounter(prometheus.CounterOpts{Name: "gitdb_secret_leaked_credentials_revoked_total",
			Help: "Live GitDB tokens found in public repos and revoked."}),
		maint: prometheus.NewCounterVec(prometheus.CounterOpts{Name: "gitdb_maintenance_runs_total",
			Help: "Weekly cruft repacks and prunes the reconciler ran, by result (design §8.1)."}, []string{"result"}),
		poolSyncs: prometheus.NewCounterVec(prometheus.CounterOpts{Name: "gitdb_pool_syncs_total",
			Help: "Fork-network pool syncs the reconciler ran, by result (design §8.2)."}, []string{"result"}),
		backups: prometheus.NewCounterVec(prometheus.CounterOpts{Name: "gitdb_backups_total",
			Help: "Backup bundles written, by kind and result (design §9.2)."}, []string{"kind", "result"}),
		backupBytes: prometheus.NewCounter(prometheus.CounterOpts{Name: "gitdb_backup_bytes_total",
			Help: "Bytes of encrypted backup bundles uploaded."}),
		backupAge: prometheus.NewGauge(prometheus.GaugeOpts{Name: "gitdb_backup_oldest_unbacked_seconds",
			Help: "Age of the oldest pushed change, over all repos, that is in no backup: the RPO alert's input."}),
		backupOverdue: prometheus.NewGauge(prometheus.GaugeOpts{Name: "gitdb_backup_overdue_repos",
			Help: "Repos with a change older than twice backup_interval that is in no backup."}),
		kekRotations: prometheus.NewCounter(prometheus.CounterOpts{Name: "gitdb_kek_rotations_total",
			Help: "Org KEK rotations, each followed by re-wrapping the org's backups rows (design §11.8)."}),
		restores: prometheus.NewCounterVec(prometheus.CounterOpts{Name: "gitdb_restores_total",
			Help: "Repo restores from backup the reconciler ran, by result (design §9.2)."}, []string{"result"}),
		restoreTests: prometheus.NewCounterVec(prometheus.CounterOpts{Name: "gitdb_restore_tests_total",
			Help: "Daily restore tests of sampled backups, by result; a failure is the alert (design §9.2)."}, []string{"result"}),
		expired: prometheus.NewCounter(prometheus.CounterOpts{Name: "gitdb_backups_expired_total",
			Help: "Backup bundles deleted past backup_retention (design §11.10)."}),
		gitAccess: prometheus.NewCounter(prometheus.CounterOpts{Name: "gitdb_git_access_pruned_total",
			Help: "Git access records deleted past git_access_retention (M5.E2)."}),
		swept: prometheus.NewCounter(prometheus.CounterOpts{Name: "gitdb_backup_orphans_deleted_total",
			Help: "Objects of backups that died before their manifest or row, deleted by the sweep (F17)."}),
		transfers: prometheus.NewCounterVec(prometheus.CounterOpts{Name: "gitdb_repo_transfers_total",
			Help: "Accepted repo transfers between orgs the reconciler carried out, by result (M5.M1)."}, []string{"result"}),
		erasures: prometheus.NewCounterVec(prometheus.CounterOpts{Name: "gitdb_org_erasures_total",
			Help: "Org erasure passes, by result; an erasure retries until every step is done (design §11.10)."}, []string{"result"}),
	}
	for _, c := range []prometheus.Collector{m.runs, m.seconds, m.lastSuccess, m.heals, m.dead, m.aborted, m.behind, m.placed, m.moved,
		m.rescans, m.findings, m.revoked, m.maint, m.poolSyncs, m.backups, m.backupBytes, m.backupAge, m.backupOverdue, m.kekRotations,
		m.restores, m.restoreTests, m.erasures, m.expired, m.gitAccess, m.swept, m.transfers} {
		_ = f.Register(c)
	}
	m.status = newStatusMetrics()
	for _, c := range m.status.collectors() {
		_ = f.Register(c)
	}
	m.kekErrors = prometheus.NewCounterVec(prometheus.CounterOpts{Name: "gitdb_kek_errors_total",
		Help: "KEK store failures by operation (get, wrap, unwrap, rotate, destroy): F32, or a misconfigured store."}, []string{"op"})
	_ = f.Register(m.kekErrors)
	if cfg.OrgKEKs != nil {
		cfg.OrgKEKs = countingKEKs{OrgKEKs: cfg.OrgKEKs, errs: m.kekErrors}
	}
	return &Reconciler{cfg: cfg, m: m}
}

// Loop is one periodic reconciler job (M2.C1).
type Loop struct {
	Name     string
	Interval time.Duration
	Run      func(ctx context.Context) error
	// Changes marks a loop that changes repos or their records; it pauses while gitdb is
	// read-only (migration 0046). Healing, replacing, marking dead, backups and keys go on:
	// replicas have to be kept safe whatever the mode.
	Changes bool
}

// Loops returns the reconciler's loops.
func (r *Reconciler) Loops() []Loop {
	healEvery := max(r.cfg.HealAfter/2, time.Second)
	loops := []Loop{
		{Name: "heal", Interval: healEvery, Run: r.Heal},
		{Name: "replace", Interval: healEvery, Run: r.Replace},
		{Name: "mark-dead", Interval: max(r.cfg.HeartbeatTTL/2, time.Second), Run: r.MarkDead},
		{Name: "status", Interval: 15 * time.Second, Run: r.Status},
		{Name: "sweep-txns", Interval: max(min(r.cfg.TxnTTL/4, time.Minute), time.Second), Run: r.SweepTxns},
	}
	loops = append(loops, Loop{Name: "secret-rescan", Interval: r.rescanInterval(), Run: r.Rescan, Changes: true},
		Loop{Name: "import-scan", Interval: r.rescanInterval(), Run: r.ScanImports, Changes: true},
		Loop{Name: "maintenance", Interval: time.Minute, Run: r.Maintain, Changes: true},
		Loop{Name: "pool-sync", Interval: time.Minute, Run: r.SyncPools, Changes: true},
		Loop{Name: "erasure", Interval: time.Minute, Run: r.Erasures, Changes: true},
		Loop{Name: "purge-deleted", Interval: time.Minute, Run: r.PurgeDeleted, Changes: true},
		Loop{Name: "transfer", Interval: 10 * time.Second, Run: r.Transfers, Changes: true},
		Loop{Name: "git-access-prune", Interval: 10 * time.Minute, Run: r.PruneGitAccess})
	if r.cfg.OrgKEKs != nil {
		loops = append(loops, Loop{Name: "backup", Interval: time.Minute, Run: r.Backups},
			Loop{Name: "rotate-keks", Interval: time.Hour, Run: r.RotateKEKs})
		if r.cfg.Objects != nil {
			loops = append(loops, Loop{Name: "restore", Interval: 5 * time.Second, Run: r.Restores, Changes: true},
				Loop{Name: "restore-test", Interval: time.Hour, Run: r.RestoreTests, Changes: true},
				Loop{Name: "backup-expire", Interval: time.Hour, Run: r.ExpireBackups})
		}
	}
	if r.cfg.KEK != nil && r.cfg.SessionKeyRotation > 0 {
		loops = append(loops, Loop{Name: "rotate-keys", Interval: max(min(r.cfg.SessionKeyRotation/8, time.Minute), time.Second), Run: r.RotateKeys})
	}
	return loops
}

// RotateKeys keeps router_keys current (M2.C5, design §10.3).
func (r *Reconciler) RotateKeys(ctx context.Context) error {
	lead := r.cfg.KeyLead
	if lead <= 0 {
		lead = 2 * time.Minute // twice the routers' refresh period
	}
	added, deleted, err := r.cfg.Store.RotateRouterKeys(ctx, r.cfg.SessionKeyRotation, lead,
		func(ctx context.Context) (string, []byte, error) { return keys.NewRouterKey(ctx, r.cfg.KEK) })
	if added {
		r.cfg.Log.InfoContext(ctx, "router key added")
	}
	if deleted > 0 {
		r.cfg.Log.InfoContext(ctx, "router keys retired", "count", deleted)
	}
	return err
}

// Run runs every loop until ctx ends. Each loop's first pass starts at once.
func (r *Reconciler) Run(ctx context.Context) error {
	var wg sync.WaitGroup
	for _, l := range r.Loops() {
		wg.Go(func() { r.runLoop(ctx, l) })
	}
	wg.Wait()
	return nil
}

func (r *Reconciler) runLoop(ctx context.Context, l Loop) {
	t := r.cfg.Clock.NewTicker(l.Interval)
	defer t.Stop()
	for {
		r.Pass(ctx, l)
		select {
		case <-ctx.Done():
			return
		case <-t.Chan():
		}
	}
}

// Pass runs one pass of l with metrics and logging.
func (r *Reconciler) Pass(ctx context.Context, l Loop) {
	if l.Changes && r.cfg.ReadOnly != nil {
		if _, ro := r.cfg.ReadOnly(ctx); ro {
			r.m.runs.WithLabelValues(l.Name, "paused").Inc()
			return
		}
	}
	start := r.cfg.Clock.Now()
	err := l.Run(ctx)
	r.m.seconds.WithLabelValues(l.Name).Observe(r.cfg.Clock.Since(start).Seconds())
	switch {
	case err == nil:
		r.m.runs.WithLabelValues(l.Name, "ok").Inc()
		r.m.lastSuccess.WithLabelValues(l.Name).Set(float64(r.cfg.Clock.Now().Unix()))
	case ctx.Err() != nil:
	default:
		r.m.runs.WithLabelValues(l.Name, "error").Inc()
		r.cfg.Log.WarnContext(ctx, "reconciler loop failed", "loop", l.Name, "err", err)
	}
}

// MarkDead marks nodes dead once their heartbeat is older than heartbeat_ttl + dead_after
// (design §7.1). It is deliberately slow: being dead starts re-replication.
func (r *Reconciler) MarkDead(ctx context.Context) error {
	ids, err := r.cfg.Store.MarkDead(ctx, r.cfg.HeartbeatTTL+r.cfg.DeadAfter)
	for _, id := range ids {
		r.m.dead.Inc()
		r.cfg.Log.WarnContext(ctx, "node marked dead", "node_id", id)
	}
	return err
}

// SweepTxns aborts txns stuck in preparing or promoted for longer than txn_ttl (M2.C4).
func (r *Reconciler) SweepTxns(ctx context.Context) error {
	n, err := r.cfg.Store.AbortStale(ctx, r.cfg.TxnTTL)
	if n > 0 {
		r.m.aborted.Add(float64(n))
		r.cfg.Log.InfoContext(ctx, "aborted stale txns", "count", n)
	}
	return err
}

// Heal sends Heal to every replica behind for longer than heal_after (design §7, M2.C2), at
// most HealConcurrency at a time, picking the least-loaded sibling at or past the target.
func (r *Reconciler) Heal(ctx context.Context) error {
	lags, err := r.cfg.Store.Lagging(ctx, r.cfg.HealAfter, r.cfg.HeartbeatTTL, r.cfg.Quorum, r.cfg.HealBatch)
	if err != nil {
		return err
	}
	r.m.behind.Set(float64(len(lags)))
	sem := make(chan struct{}, r.cfg.HealConcurrency)
	var wg sync.WaitGroup
	var mu sync.Mutex
	var errs []error
	for _, lag := range lags {
		sib := pickSibling(lag)
		select {
		case sem <- struct{}{}:
		case <-ctx.Done():
			wg.Wait()
			return ctx.Err()
		}
		wg.Go(func() {
			defer func() { <-sem }()
			if err := r.healOne(ctx, lag, sib); err != nil {
				mu.Lock()
				errs = append(errs, err)
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	if len(errs) > 0 {
		return fmt.Errorf("%d of %d heals failed; first: %w", len(errs), len(lags), errs[0])
	}
	return nil
}

func (r *Reconciler) healOne(ctx context.Context, lag Lag, sibling transport.NodeID) error {
	cl, err := r.cfg.Nodes.Get(lag.Node)
	if err != nil {
		r.m.heals.WithLabelValues("unavailable").Inc()
		return fmt.Errorf("heal repo %d on %s: %w", lag.Repo, lag.Node, err)
	}
	hctx, cancel := context.WithTimeout(ctx, r.cfg.HealTimeout)
	defer cancel()
	got, err := cl.Heal(hctx, lag.Repo, lag.Target, sibling)
	if err != nil {
		result := "error"
		if errors.Is(err, transport.ErrUnavailable) {
			result = "unavailable"
		}
		r.m.heals.WithLabelValues(result).Inc()
		return fmt.Errorf("heal repo %d on %s from %s: %w", lag.Repo, lag.Node, sibling, err)
	}
	r.m.heals.WithLabelValues("ok").Inc()
	r.cfg.Log.InfoContext(ctx, "healed replica", "repo", int64(lag.Repo), "node_id", string(lag.Node),
		"from", int64(lag.Applied), "to", int64(got), "sibling", string(sibling))
	if lag.State == "healing" {
		done, err := r.cfg.Store.FinishSeed(ctx, lag.Repo, lag.Node, r.cfg.ReplicationFactor)
		if err != nil {
			return fmt.Errorf("finish seed of repo %d on %s: %w", lag.Repo, lag.Node, err)
		}
		if done {
			r.cfg.Log.InfoContext(ctx, "replica seeded", "repo", int64(lag.Repo), "node_id", string(lag.Node))
		}
	}
	return nil
}

// Replace adds a healing replica for every repo that has one on a dead or draining node and
// is below the replication factor on active nodes (M2.C3). The heal loop then seeds it, and
// once it is current flips it to healthy and retires the old one. At most every spreadEvery it
// also raises repos below the replication factor, then moves replicas the same way: those
// sharing a host or zone onto a better-placed node, then those on a full node onto an
// emptier one.
func (r *Reconciler) Replace(ctx context.Context) error {
	placed, err := r.cfg.Store.AddReplacements(ctx, r.cfg.ReplicationFactor, r.cfg.Quorum, r.cfg.ReplaceConcurrency, r.cfg.HeartbeatTTL, r.cfg.HealBatch)
	for _, p := range placed {
		r.m.placed.Inc()
		r.cfg.Log.InfoContext(ctx, "replica placed", "repo", int64(p.Repo), "node_id", string(p.Node))
	}
	if err != nil {
		return err
	}
	now := r.cfg.Clock.Now()
	if now.Sub(r.lastSpread) < spreadEvery {
		return nil
	}
	r.lastSpread = now
	raised, err := r.cfg.Store.AddMissingReplicas(ctx, r.cfg.ReplicationFactor, r.cfg.ReplaceConcurrency, r.cfg.HeartbeatTTL, r.cfg.HealBatch)
	for _, p := range raised {
		r.m.moved.WithLabelValues("replication").Inc()
		r.cfg.Log.InfoContext(ctx, "replica placed to raise its repo to replication_factor", "repo", int64(p.Repo), "node_id", string(p.Node))
	}
	if err != nil {
		return err
	}
	moved, err := r.cfg.Store.AddSpreadMoves(ctx, r.cfg.ReplaceConcurrency, r.cfg.HeartbeatTTL, r.cfg.HealBatch)
	for _, p := range moved {
		r.m.moved.WithLabelValues("spread").Inc()
		r.cfg.Log.InfoContext(ctx, "replica placed to spread its repo", "repo", int64(p.Repo), "node_id", string(p.Node))
	}
	if err != nil {
		return err
	}
	moved, err = r.cfg.Store.AddSpaceMoves(ctx, r.cfg.RebalanceThreshold, r.cfg.ReplaceConcurrency, r.cfg.HeartbeatTTL, r.cfg.HealBatch)
	for _, p := range moved {
		r.m.moved.WithLabelValues("space").Inc()
		r.cfg.Log.InfoContext(ctx, "replica placed to move its repo off a full node", "repo", int64(p.Repo), "node_id", string(p.Node))
	}
	return err
}

// pickSibling chooses where a heal fetches from: the least-loaded sibling at or past the
// target, ties to the one furthest ahead, then by id so the choice is stable. When no sibling
// has reached the target (every Apply of a commit failed), the furthest-ahead one is used: the
// commit's objects were promoted on Q replicas (I1), and the node may need none of them. With
// no sibling at all the node heals from its own disk.
func pickSibling(lag Lag) transport.NodeID {
	better := func(a, b *Sibling) bool {
		aOK, bOK := a.Applied >= lag.Target, b.Applied >= lag.Target
		switch {
		case aOK != bOK:
			return aOK
		case !aOK && a.Applied != b.Applied:
			return a.Applied > b.Applied
		case a.Load != b.Load:
			return a.Load < b.Load
		case a.Applied != b.Applied:
			return a.Applied > b.Applied
		}
		return a.Node < b.Node
	}
	var best *Sibling
	for i := range lag.Siblings {
		s := &lag.Siblings[i]
		if s.Node != lag.Node && (best == nil || better(s, best)) {
			best = s
		}
	}
	if best == nil {
		return ""
	}
	return best.Node
}
