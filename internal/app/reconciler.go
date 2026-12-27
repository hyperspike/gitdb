package app

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jonboulle/clockwork"
	"github.com/prometheus/client_golang/prometheus"
	"golang.org/x/sync/errgroup"

	"github.com/hyperspike/gitdb/internal/config"
	"github.com/hyperspike/gitdb/internal/keys"
	"github.com/hyperspike/gitdb/internal/objstore"
	"github.com/hyperspike/gitdb/internal/reconciler"
	"github.com/hyperspike/gitdb/internal/scan"
	"github.com/hyperspike/gitdb/internal/store"
	"github.com/hyperspike/gitdb/internal/telemetry"
	"github.com/hyperspike/gitdb/internal/transport"
)

// ReconcilerLockKey is the pg_advisory_lock key held by the active reconciler (design §7).
const ReconcilerLockKey int64 = 0x67697464625f7263 // "gitdb_rc"

// ReconcilerDeps are RunReconciler's dependencies.
type ReconcilerDeps struct {
	Deps
	// Dialer connects to nodes; nil uses gRPC with the configured TLS.
	Dialer transport.Dialer
}

// RunReconciler runs gitdb-reconciler until ctx ends (M2.C1). Every instance polls for the
// advisory lock every reconciler_lock_poll; the one holding it runs the loops of design §7.
// The lock lives on one dedicated connection. If that connection fails, the leader stops every
// loop before it tries for the lock again, so two leaders never run loops at once.
func RunReconciler(ctx context.Context, cfg config.Reconciler, d ReconcilerDeps) error {
	instance := instanceName(cfg.Common, "reconciler")
	d.defaults("gitdb-reconciler", instance, cfg.Common)
	log := d.Log
	if err := checkSecrets(&cfg, cfg.Common, log); err != nil {
		return err
	}
	if err := checkRetention(cfg); err != nil {
		return err
	}

	pool, err := openStore(ctx, cfg.Common, log)
	if err != nil {
		return err
	}
	defer pool.Close()
	if d.Dialer == nil {
		rpc := telemetry.NewRPCMetrics(d.Registry, "client")
		if d.Dialer, err = RouterDialer(ctx, cfg.Common, cfg.ControlRPCTimeout.D(), cfg.ReconnectMax.D(), 0, 0, rpc, log, d.Registry); err != nil {
			return err
		}
	}
	reg := transport.NewRegistry(NodeSource(pool), d.Dialer)
	defer func() { _ = reg.Close() }()
	if err := reg.Refresh(ctx); err != nil {
		log.WarnContext(ctx, "node registry incomplete", "err", err)
	}
	var kek keys.KEK
	if cfg.PlatformKEKFile != "" {
		if kek, err = keys.LoadFileKEK(cfg.PlatformKEKFile); err != nil {
			return fmt.Errorf("platform KEK: %w", err)
		}
	} else {
		log.WarnContext(ctx, "platform_kek_file is not set: router session keys are not rotated")
	}
	// The rule set the nodes scan with is compiled into this binary too; a rolling upgrade
	// that changes it re-baselines every repo once.
	var rules string
	if engine, err := scan.Default(); err == nil {
		rules = engine.Version()
	} else {
		log.Warn("secret scan rules unavailable; no baselines", "err", err)
	}
	var (
		orgKEKs keys.OrgKEKs
		objects objstore.Store
	)
	if cfg.KEKStore != "" {
		if orgKEKs, err = keys.ParseOrgKEKs(ctx, cfg.KEKStore, cfg.KEKTokenFile); err != nil {
			return fmt.Errorf("kek_store: %w", err)
		}
		// Compose and tests: make the bucket. A production bucket exists already (made by the
		// operator with versioning and object lock, design §9.1), so a refusal is only logged.
		if objects, err = openObjects(cfg.ObjectStore); err != nil {
			return err
		} else if s3, ok := objects.(*objstore.S3); ok {
			if err := s3.EnsureBucket(ctx); err != nil {
				log.WarnContext(ctx, "object store bucket", "err", err)
			}
		}
	} else {
		log.WarnContext(ctx, "kek_store is not set: repo backups are off")
	}
	if cfg.ReplicationFactor == 1 {
		msg := "replication_factor is 1: each repo has one replica, and losing its disk loses every push since the last backup (the RPO is backup_interval)"
		if cfg.KEKStore == "" {
			msg = "replication_factor is 1 and backups are off: losing a node's disk loses its repos for good"
		}
		log.WarnContext(ctx, msg, "profile", cfg.Profile)
	}
	rec := reconciler.New(reconciler.Config{
		Store: store.ReconcilerStore{Pool: pool}, Nodes: reg, Clock: d.Clock, Log: log, Registerer: d.Registry,
		Quorum: cfg.WriteQuorum, ReplicationFactor: cfg.ReplicationFactor, ReplaceConcurrency: cfg.ReplaceConcurrency,
		RebalanceThreshold: cfg.RebalanceThreshold,
		HealAfter:          cfg.HealAfter.D(), TxnTTL: cfg.TxnTTL.D(),
		HeartbeatTTL: cfg.HeartbeatTTL.D(), DeadAfter: cfg.DeadAfter.D(),
		KEK: kek, SessionKeyRotation: cfg.SessionKeyRotation.D(), RulesVersion: rules,
		OrgKEKs: orgKEKs, BackupInterval: cfg.BackupInterval.D(), BackupFullInterval: cfg.BackupFullInterval.D(),
		BackupRetention: cfg.BackupRetention.D(), DeleteGrace: cfg.DeleteGrace.D(), GitAccessRetention: cfg.GitAccessRetention.D(), KEKRotation: cfg.KEKRotation.D(), Objects: objects,
		ReadOnly: store.NewReadOnlyCache(pool, 5*time.Second).ReadOnly,
	})
	leader := prometheus.NewGauge(prometheus.GaugeOpts{Name: "gitdb_reconciler_leader",
		Help: "1 while this reconciler holds the advisory lock and runs the loops."})
	_ = d.Registry.Register(leader)

	h := &health{}
	g, gctx := errgroup.WithContext(ctx)
	if err := common(gctx, g, "gitdb-reconciler", instance, cfg.Common, d.Deps, h); err != nil {
		return err
	}
	g.Go(func() error {
		t := d.Clock.NewTicker(registryRefresh(cfg.HeartbeatTTL.D()))
		defer t.Stop()
		for {
			select {
			case <-gctx.Done():
				return nil
			case <-t.Chan():
				if err := reg.Refresh(gctx); err != nil && gctx.Err() == nil {
					log.WarnContext(gctx, "node registry refresh", "err", err)
				}
			}
		}
	})
	// A standby is ready too: it is healthy, only not leading (gitdb_reconciler_leader says
	// which). Otherwise a rolling update would wait forever on the second instance.
	h.ready.Store(true)
	d.Ready()
	g.Go(func() error {
		for gctx.Err() == nil {
			err := lead(gctx, pool, d.Clock, cfg.LockPoll.D(), log, func(lctx context.Context) {
				leader.Set(1)
				defer leader.Set(0)
				_ = rec.Run(lctx)
			})
			if err != nil && gctx.Err() == nil {
				log.WarnContext(gctx, "reconciler leadership lost; stopped every loop", "err", err)
				select {
				case <-gctx.Done():
				case <-d.Clock.After(cfg.LockPoll.D()):
				}
			}
		}
		return nil
	})
	err = g.Wait()
	if ctx.Err() != nil {
		return nil
	}
	return err
}

// lead waits for the advisory lock on a dedicated connection, then runs fn with a context
// that ends when the connection stops answering. It returns once fn has returned, after
// closing the connection, which releases the lock if the session is still alive.
func lead(ctx context.Context, pool *pgxpool.Pool, clock clockwork.Clock, poll time.Duration, log *slog.Logger, fn func(context.Context)) error {
	conn, err := pool.Acquire(ctx)
	if err != nil {
		return err
	}
	// Never hand this connection back to the pool: it may hold the lock.
	defer func() {
		_ = conn.Conn().Close(context.WithoutCancel(ctx))
		conn.Release()
	}()
	for {
		var got bool
		if err := conn.QueryRow(ctx, "SELECT pg_try_advisory_lock($1)", ReconcilerLockKey).Scan(&got); err != nil {
			return fmt.Errorf("reconciler lock: %w", err)
		}
		if got {
			break
		}
		select {
		case <-ctx.Done():
			return nil
		case <-clock.After(poll):
		}
	}
	log.InfoContext(ctx, "reconciler lock acquired; running loops")
	lctx, cancel := context.WithCancelCause(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		fn(lctx)
	}()
	t := clock.NewTicker(poll)
	defer t.Stop()
	for {
		select {
		case <-done:
			cancel(nil)
			return nil
		case <-t.Chan():
			pctx, pcancel := context.WithTimeout(ctx, max(poll, time.Second))
			err := conn.Ping(pctx)
			pcancel()
			if err != nil && ctx.Err() == nil {
				err = fmt.Errorf("lock session: %w", err)
				cancel(err)
				<-done // every loop has stopped before the lock may be taken again
				return err
			}
		}
	}
}

// checkRetention refuses settings that would break a published bound (design §11.8, §11.10):
// a KEK rotated within backup retention would leave three versions live, and a KEK-store
// snapshot that outlives the erasure window keeps a destroyed KEK readable past it; and a
// deleted repo kept past backup retention could no longer fall back on a backup.
func checkRetention(cfg config.Reconciler) error {
	if r := cfg.KEKRotation.D(); r > 0 && r <= cfg.BackupRetention.D() {
		return fmt.Errorf("kek_rotation (%s) must exceed backup_retention (%s)", cfg.KEKRotation, cfg.BackupRetention)
	}
	if cfg.DeleteGrace.D() > cfg.BackupRetention.D() {
		return fmt.Errorf("delete_grace (%s) must not exceed backup_retention (%s): a deleted repo could outlive its backups", cfg.DeleteGrace, cfg.BackupRetention)
	}
	if cfg.KEKSnapshotRetention.D() >= cfg.ErasureWindow.D() {
		return fmt.Errorf("kek_snapshot_retention (%s) must be shorter than erasure_window (%s): a destroyed KEK would survive in the KEK store's snapshots",
			cfg.KEKSnapshotRetention, cfg.ErasureWindow)
	}
	return nil
}
