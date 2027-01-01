// Package app wires each service from its config and injected dependencies. The cmd binaries
// and the in-process test cluster both start services through it, so tests run the same code
// as production. Logic packages (node, router, reconciler) never import gRPC or pgx; this
// package is where those are plugged in.
package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jonboulle/clockwork"
	"github.com/prometheus/client_golang/prometheus"
	"golang.org/x/sync/errgroup"

	"github.com/hyperspike/gitdb/internal/config"
	"github.com/hyperspike/gitdb/internal/failpoint"
	"github.com/hyperspike/gitdb/internal/objstore"
	"github.com/hyperspike/gitdb/internal/store"
	"github.com/hyperspike/gitdb/internal/telemetry"
	tgrpc "github.com/hyperspike/gitdb/internal/transport/grpc"
)

// ErrKilled is a cancellation cause that stops a service at once instead of gracefully, as a
// crash would. testcluster's Kill uses it.
var ErrKilled = errors.New("killed")

// Deps are the dependencies a service takes instead of reaching for globals. Zero values get
// production defaults.
type Deps struct {
	Clock    clockwork.Clock
	Log      *slog.Logger
	Registry *prometheus.Registry
	// HTTP serves /metrics, /livez and /readyz; nil listens on telemetry.metrics_addr.
	HTTP net.Listener
	// Ready is called once the service is ready (tests use it instead of polling /readyz).
	Ready func()
	// Gatherers are served on /metrics beside Registry: registries a library keeps itself.
	Gatherers []prometheus.Gatherer
}

func (d *Deps) defaults(service, instance string, c config.Common) {
	if d.Clock == nil {
		d.Clock = clockwork.NewRealClock()
	}
	if d.Log == nil {
		d.Log = telemetry.NewLogger(telemetry.LogOptions{
			Service: service, Instance: instance, Level: c.Log.Level, Format: c.Log.Format, Out: os.Stderr})
	}
	if d.Registry == nil {
		d.Registry = telemetry.NewRegistry()
	}
	if d.Ready == nil {
		d.Ready = func() {}
	}
}

// health is a service's /livez and /readyz state.
type health struct {
	ready atomic.Bool
	// check, when set, must also pass for /readyz: the router's draining and PostgreSQL
	// checks (design §10.3).
	check func() bool
}

func (h *health) isReady() bool { return h.ready.Load() && (h.check == nil || h.check()) }

// serveHTTP serves metrics and health until ctx ends.
func serveHTTP(ctx context.Context, d Deps, addr string, h *health) error {
	mux := http.NewServeMux()
	mux.Handle("/metrics", telemetry.MetricsHandler(d.Registry, d.Gatherers...))
	mux.HandleFunc("/livez", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	mux.HandleFunc("/readyz", func(w http.ResponseWriter, _ *http.Request) {
		if !h.isReady() {
			http.Error(w, "not ready", http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
	})
	if failpoint.Enabled {
		mux.Handle("/failpoints/", http.StripPrefix("/failpoints", failpoint.Handler()))
	}
	lis := d.HTTP
	if lis == nil {
		var err error
		if lis, err = net.Listen("tcp", addr); err != nil {
			return fmt.Errorf("listen %s: %w", addr, err)
		}
	}
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	return serveUntil(ctx, func() error { return srv.Serve(lis) }, func(c context.Context) error { return srv.Shutdown(c) })
}

// servePprof serves /debug/pprof on its localhost-only address, if one is configured.
func servePprof(ctx context.Context, addr string) error {
	if addr == "" {
		return nil
	}
	srv, err := telemetry.PprofServer(addr)
	if err != nil {
		return err
	}
	return serveUntil(ctx, srv.ListenAndServe, func(c context.Context) error { return srv.Shutdown(c) })
}

// serveUntil runs serve until ctx ends, then shuts it down within 5s.
func serveUntil(ctx context.Context, serve func() error, shutdown func(context.Context) error) error {
	errc := make(chan error, 1)
	go func() { errc <- serve() }()
	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}
	sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	err := shutdown(sctx)
	if serr := <-errc; !errors.Is(serr, http.ErrServerClosed) && serr != nil {
		err = errors.Join(err, serr)
	}
	return err
}

// openStore connects to PostgreSQL and refuses a schema newer than this build.
func openStore(ctx context.Context, c config.Common, log *slog.Logger) (*pgxpool.Pool, error) {
	pool, err := store.Open(ctx, c.PG.DSN)
	if err != nil {
		return nil, err
	}
	if _, err := store.CheckSchema(ctx, pool, log); err != nil {
		pool.Close()
		return nil, err
	}
	return pool, nil
}

// tlsFiles are a service's mTLS files, reloaded when they change (M4.X1).
// The files are checked until ctx ends, so a renewal is logged and counted even when no new
// connection asks for it.
func tlsFiles(ctx context.Context, c config.TLS, log *slog.Logger, reg prometheus.Registerer) tgrpc.TLSFiles {
	reloads := tlsReloads(reg)
	return tgrpc.TLSFiles{CAFile: c.CAFile, CertFile: c.CertFile, KeyFile: c.KeyFile, TrustDomain: c.TrustDomain, Watch: ctx,
		OnError: func(err error) {
			reloads.WithLabelValues("mtls", "error").Inc()
			log.Error("mTLS files changed but could not be loaded; keeping the previous certificate", "err", err)
		},
		OnReload: func() {
			reloads.WithLabelValues("mtls", "ok").Inc()
			log.Info("mTLS certificate reloaded", "cert_file", c.CertFile)
		},
	}
}

// checkSecrets refuses secret files other users can read, before anything starts (M4.X1),
// and warns about a PostgreSQL password written into the DSN.
func checkSecrets(cfg any, c config.Common, log *slog.Logger) error {
	if err := config.CheckSecretFiles(cfg); err != nil {
		return fmt.Errorf("secret files: %w", err)
	}
	if config.DSNHasPassword(c.PG.DSN) {
		log.Warn("pg.dsn carries a password; use a client certificate (sslcert, sslkey) or a passfile from the secret store")
	}
	return nil
}

// common starts what every service runs beside its own work: tracing, HTTP and pprof.
func common(ctx context.Context, g *errgroup.Group, service, instance string, c config.Common, d Deps, h *health) error {
	shutdown, err := telemetry.InitTracing(ctx, telemetry.TraceOptions{Service: service, Instance: instance,
		Endpoint: c.Telemetry.OTLPEndpoint, Insecure: c.Telemetry.OTLPInsecure, SampleRatio: c.Telemetry.TraceSampleRatio})
	if err != nil {
		return err
	}
	g.Go(func() error {
		<-ctx.Done()
		sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		return shutdown(sctx)
	})
	registerCertExpiry(d.Registry, map[string]string{"mtls": c.TLS.CertFile, "ca": c.TLS.CAFile})
	g.Go(func() error { return serveHTTP(ctx, d, c.Telemetry.MetricsAddr, h) })
	g.Go(func() error { return servePprof(ctx, c.Telemetry.PprofAddr) })
	return nil
}

func instanceName(c config.Common, fallback string) string {
	if c.Instance != "" {
		return c.Instance
	}
	if h, err := os.Hostname(); err == nil {
		return h
	}
	return fallback
}

func int32Size(s config.Size) int32 {
	if s > 1<<30 {
		return 1 << 30
	}
	return int32(s) // #nosec G115 -- bounded above
}

// openObjects returns the object store cfg names, or nil when no bucket is set.
func openObjects(cfg config.ObjectStore) (objstore.Store, error) {
	if cfg.Bucket == "" {
		return nil, nil
	}
	oc := objstore.Config{Endpoint: cfg.Endpoint, Region: cfg.Region, Bucket: cfg.Bucket, AccessKey: cfg.AccessKey}
	if cfg.SecretKeyFile != "" {
		b, err := os.ReadFile(cfg.SecretKeyFile)
		if err != nil {
			return nil, fmt.Errorf("object store secret key: %w", err)
		}
		oc.SecretKey = strings.TrimSpace(string(b))
	}
	return objstore.NewS3(oc)
}
