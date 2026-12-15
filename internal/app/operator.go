package app

import (
	"context"
	"fmt"

	"github.com/go-logr/logr"
	"golang.org/x/sync/errgroup"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	"github.com/hyperspike/gitdb/internal/config"
	"github.com/hyperspike/gitdb/internal/operator"
	"github.com/hyperspike/gitdb/internal/store"
)

// OperatorDeps are RunOperator's dependencies.
type OperatorDeps struct {
	Deps
	// Kube is the API server's config; nil uses the in-cluster one (or $KUBECONFIG).
	Kube *rest.Config
}

// RunOperator runs gitdb-operator until ctx ends (M4.K1): the NodeSet controller, with
// PostgreSQL as gitdb_operator.
func RunOperator(ctx context.Context, cfg config.Operator, d OperatorDeps) error {
	instance := instanceName(cfg.Common, "operator")
	d.defaults("gitdb-operator", instance, cfg.Common)
	log := d.Log
	if err := checkSecrets(&cfg, cfg.Common, log); err != nil {
		return err
	}
	ctrl.SetLogger(logr.FromSlogHandler(log.Handler()))
	pool, err := openStore(ctx, cfg.Common, log)
	if err != nil {
		return err
	}
	defer pool.Close()

	kube := d.Kube
	if kube == nil {
		if kube, err = ctrl.GetConfig(); err != nil {
			return fmt.Errorf("kubernetes: %w", err)
		}
	}
	scheme, err := operator.Scheme()
	if err != nil {
		return err
	}
	opts := ctrl.Options{
		Scheme:                  scheme,
		Metrics:                 metricsserver.Options{BindAddress: "0"}, // ours serve /metrics
		HealthProbeBindAddress:  "0",
		LeaderElection:          cfg.LeaderElection,
		LeaderElectionID:        "gitdb-operator.gitdb.hyperspike.io",
		LeaderElectionNamespace: cfg.Namespace,
		// The drain and rollout steps aren't safe twice at once: give up leadership by exiting.
		LeaderElectionReleaseOnCancel: true,
	}
	if cfg.Namespace != "" {
		opts.Cache = cache.Options{DefaultNamespaces: map[string]cache.Config{cfg.Namespace: {}}}
	}
	mgr, err := ctrl.NewManager(kube, opts)
	if err != nil {
		return fmt.Errorf("manager: %w", err)
	}
	r := &operator.Reconciler{
		Client: mgr.GetClient(), Reader: mgr.GetAPIReader(), DB: store.OperatorStore{Pool: pool}, Log: log,
		ManageLogins: cfg.ManageNodeLogins, Alive: cfg.HeartbeatTTL.D(), Resync: cfg.Resync.D(), Now: d.Clock.Now,
	}
	if err := r.SetupWithManager(mgr); err != nil {
		return err
	}
	_ = mgr.AddHealthzCheck("ping", healthz.Ping)

	h := &health{}
	g, gctx := errgroup.WithContext(ctx)
	if err := common(gctx, g, "gitdb-operator", instance, cfg.Common, d.Deps, h); err != nil {
		return err
	}
	g.Go(func() error {
		// Ready once the caches have synced, whether or not this replica leads.
		if mgr.GetCache().WaitForCacheSync(gctx) {
			h.ready.Store(true)
			d.Ready()
		}
		return nil
	})
	g.Go(func() error { return mgr.Start(gctx) })
	log.InfoContext(ctx, "gitdb-operator started", "namespace", cfg.Namespace, "leader_election", cfg.LeaderElection)
	return g.Wait()
}
