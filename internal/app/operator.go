package app

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/go-logr/logr"
	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"golang.org/x/sync/errgroup"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	crmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"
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

// RunOperator runs gitdb-operator until ctx ends (M4.K1): the NodeSet controller. Each NodeSet
// names the Secret the operator logs in to its PostgreSQL with, as gitdb_operator; pg.dsn, if
// set, is the login for NodeSets that name none (a Helm install's operator, which runs one
// GitDB cluster).
func RunOperator(ctx context.Context, cfg config.Operator, d OperatorDeps) error {
	instance := instanceName(cfg.Common, "operator")
	d.defaults("gitdb-operator", instance, cfg.Common)
	log := d.Log
	if err := checkSecrets(&cfg, cfg.Common, log); err != nil {
		return err
	}
	ctrl.SetLogger(logr.FromSlogHandler(log.Handler()))
	var fallback operator.DB
	if cfg.PG.DSN != "" {
		pool, err := openStore(ctx, cfg.Common, log)
		if err != nil {
			return err
		}
		defer pool.Close()
		fallback = store.OperatorStore{Pool: pool}
	}

	kube := d.Kube
	if kube == nil {
		var err error
		if kube, err = ctrl.GetConfig(); err != nil {
			return fmt.Errorf("kubernetes: %w", err)
		}
	}
	scheme, err := operator.Scheme()
	if err != nil {
		return err
	}
	managed := cache.ByObject{Label: labels.SelectorFromSet(operator.ManagedSelector)}
	opts := ctrl.Options{
		Scheme:                 scheme,
		Metrics:                metricsserver.Options{BindAddress: "0"}, // ours serve /metrics
		HealthProbeBindAddress: "0",
		LeaderElection:         cfg.LeaderElection,
		LeaderElectionID:       "gitdb-operator.gitdb.hyperspike.io",
		// The Lease lives in the operator's own namespace (the service account's), whichever
		// namespaces it watches.
		// The drain and rollout steps aren't safe twice at once: give up leadership by exiting.
		LeaderElectionReleaseOnCancel: true,
		Cache: cache.Options{
			// Only the pods and disks the operator made are cached, not every pod in the cluster.
			ByObject: map[client.Object]cache.ByObject{
				&corev1.Pod{}:                   managed,
				&corev1.PersistentVolumeClaim{}: managed,
			},
			DefaultTransform: cache.TransformStripManagedFields(),
		},
		Client: client.Options{Cache: &client.CacheOptions{
			// Read on demand, never listed, watched or cached: the operator login Secrets.
			DisableFor: []client.Object{&corev1.Secret{}},
		}},
	}
	if ns := cfg.Namespaces(); len(ns) > 0 {
		opts.Cache.DefaultNamespaces = map[string]cache.Config{}
		for _, n := range ns {
			opts.Cache.DefaultNamespaces[n] = cache.Config{}
		}
	}
	mgr, err := ctrl.NewManager(kube, opts)
	if err != nil {
		return fmt.Errorf("manager: %w", err)
	}
	dbs := &operator.Databases{Reader: mgr.GetAPIReader(), Default: fallback, Log: log}
	defer dbs.Close()
	r := &operator.Reconciler{
		Client: mgr.GetClient(), Reader: mgr.GetAPIReader(), DBs: dbs,
		Recorder:     mgr.GetEventRecorder("gitdb-operator"),
		ManageLogins: cfg.ManageNodeLogins, Alive: cfg.HeartbeatTTL.D(), Resync: cfg.Resync.D(),
		MaxConcurrentReconciles: cfg.Concurrency, Now: d.Clock.Now,
	}
	if err := r.SetupWithManager(mgr); err != nil {
		return err
	}
	// controller-runtime's own metrics (reconciles, errors, work queue) on our /metrics.
	d.Gatherers = append(d.Gatherers, ownMetrics{crmetrics.Registry})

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
	log.InfoContext(ctx, "gitdb-operator started", "namespaces", cfg.Namespaces(), "leader_election", cfg.LeaderElection,
		"default_login", fallback != nil)
	return g.Wait()
}

// ownMetrics is controller-runtime's registry less the Go runtime and process metrics, which
// it registers too and Registry already has.
type ownMetrics struct{ g prometheus.Gatherer }

func (o ownMetrics) Gather() ([]*dto.MetricFamily, error) {
	fams, err := o.g.Gather()
	return slices.DeleteFunc(fams, func(f *dto.MetricFamily) bool {
		return strings.HasPrefix(f.GetName(), "go_") || strings.HasPrefix(f.GetName(), "process_")
	}), err
}
