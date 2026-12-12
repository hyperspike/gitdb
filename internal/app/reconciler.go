package app

import (
	"context"
	"fmt"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/hyperspike/gitdb/internal/config"
)

// ReconcilerLockKey is the pg_advisory_lock key held by the active reconciler (design §7).
const ReconcilerLockKey int64 = 0x67697464625f7263 // "gitdb_rc"

// RunReconciler runs gitdb-reconciler until ctx ends. It waits for the advisory lock, so only
// one reconciler is active, then (in M0) idles; its loops arrive in M2.
func RunReconciler(ctx context.Context, cfg config.Reconciler, d Deps) error {
	instance := instanceName(cfg.Common, "reconciler")
	d.defaults("gitdb-reconciler", instance, cfg.Common)
	log := d.Log

	pool, err := openStore(ctx, cfg.Common, log)
	if err != nil {
		return err
	}
	defer pool.Close()

	h := &health{}
	g, gctx := errgroup.WithContext(ctx)
	if err := common(gctx, g, "gitdb-reconciler", instance, cfg.Common, d, h); err != nil {
		return err
	}
	g.Go(func() error {
		// The lock is held by one session, so keep one connection for the reconciler's life.
		conn, err := pool.Acquire(gctx)
		if err != nil {
			return err
		}
		defer conn.Release()
		for {
			var got bool
			if err := conn.QueryRow(gctx, "SELECT pg_try_advisory_lock($1)", ReconcilerLockKey).Scan(&got); err != nil {
				if gctx.Err() != nil {
					return nil
				}
				return fmt.Errorf("reconciler lock: %w", err)
			}
			if got {
				break
			}
			select {
			case <-gctx.Done():
				return nil
			case <-d.Clock.After(time.Second):
			}
		}
		log.InfoContext(gctx, "reconciler lock acquired; active")
		h.ready.Store(true)
		d.Ready()
		// Idle, checking the lock's session is still alive: losing it means another
		// reconciler may take over, so this one must stop.
		t := d.Clock.NewTicker(cfg.HealAfter.D())
		defer t.Stop()
		for {
			select {
			case <-gctx.Done():
				return nil
			case <-t.Chan():
				if err := conn.Ping(gctx); err != nil && gctx.Err() == nil {
					return fmt.Errorf("reconciler lost its lock session: %w", err)
				}
			}
		}
	})
	err = g.Wait()
	if ctx.Err() != nil {
		return nil
	}
	return err
}
