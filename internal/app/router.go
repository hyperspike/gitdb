package app

import (
	"context"
	"crypto/tls"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus"
	"golang.org/x/sync/errgroup"

	"github.com/hyperspike/gitdb/internal/adminapi"
	"github.com/hyperspike/gitdb/internal/auth"
	"github.com/hyperspike/gitdb/internal/config"
	"github.com/hyperspike/gitdb/internal/keys"
	"github.com/hyperspike/gitdb/internal/router"
	"github.com/hyperspike/gitdb/internal/store"
	"github.com/hyperspike/gitdb/internal/store/db"
	"github.com/hyperspike/gitdb/internal/tee"
	"github.com/hyperspike/gitdb/internal/telemetry"
	"github.com/hyperspike/gitdb/internal/transport"
	tgrpc "github.com/hyperspike/gitdb/internal/transport/grpc"
)

// RouterDeps are the router's extra dependencies.
type RouterDeps struct {
	Deps
	// Dialer connects to nodes; nil uses gRPC with the configured TLS. Tests wrap it with the
	// faulty transport.
	Dialer transport.Dialer
	// OnRegistry, when set, receives the router's node registry once it is populated.
	OnRegistry func(*transport.Registry)
	// OnRing, when set, receives the router's session key ring (platform_kek_file set).
	OnRing func(*keys.Ring)
	// Git is the git front door's listener; nil listens on https_listen.
	Git net.Listener
}

// RouterDialer is the production dialer for a router or reconciler.
func RouterDialer(c config.Common, controlTimeout, reconnectMax time.Duration, stream, conn config.Size, rpc *telemetry.RPCMetrics) (transport.Dialer, error) {
	o := tgrpc.ClientOptions{
		ControlTimeout: controlTimeout, ReconnectMax: reconnectMax, BulkStreamWindow: int32Size(stream), BulkConnWindow: int32Size(conn),
		DialOptions: rpc.DialOptions(),
	}
	if files := tlsFiles(c.TLS); !files.Empty() {
		creds, err := tgrpc.ClientTLS(files)
		if err != nil {
			return nil, err
		}
		o.TLS = creds
	}
	return tgrpc.Dialer(o), nil
}

// NodeSource lists the nodes that aren't dead, from the nodes table.
func NodeSource(pool *pgxpool.Pool) transport.Source {
	q := db.New(pool)
	return func(ctx context.Context) ([]transport.NodeAddr, error) {
		rows, err := q.ListNodes(ctx)
		if err != nil {
			return nil, err
		}
		out := make([]transport.NodeAddr, 0, len(rows))
		for _, r := range rows {
			if r.State == "dead" {
				continue
			}
			out = append(out, transport.NodeAddr{ID: transport.NodeID(r.ID), ControlAddr: r.ControlAddr, BulkAddr: r.BulkAddr})
		}
		return out, nil
	}
}

// registryRefresh is how often a router re-reads the nodes table. Address changes are rare;
// liveness comes from heartbeats and breakers, not from this.
func registryRefresh(heartbeatTTL time.Duration) time.Duration {
	return max(heartbeatTTL/6, time.Second)
}

// RunRouter runs gitdb-router until ctx ends: the git front door over HTTPS (design §5, §6),
// a node registry refreshed from PostgreSQL, and health and metrics.
func RunRouter(ctx context.Context, cfg config.Router, d RouterDeps) error {
	instance := instanceName(cfg.Common, "router")
	d.defaults("gitdb-router", instance, cfg.Common)
	log := d.Log

	pool, err := openStore(ctx, cfg.Common, log)
	if err != nil {
		return err
	}
	defer pool.Close()
	if d.Dialer == nil {
		rpc := telemetry.NewRPCMetrics(d.Registry, "client")
		if d.Dialer, err = RouterDialer(cfg.Common, cfg.ControlRPCTimeout.D(), cfg.ReconnectMax.D(), cfg.BulkStreamWindow, cfg.BulkConnWindow, rpc); err != nil {
			return err
		}
	}
	reg := transport.NewRegistry(NodeSource(pool), d.Dialer)
	defer func() { _ = reg.Close() }()
	if err := reg.Refresh(ctx); err != nil {
		log.WarnContext(ctx, "node registry incomplete", "err", err)
	}
	if d.OnRegistry != nil {
		d.OnRegistry(reg)
	}

	rt, err := newRouter(cfg, d, instance, pool, reg)
	if err != nil {
		return err
	}
	var ring *keys.Ring
	var kek keys.KEK
	if cfg.PlatformKEKFile != "" {
		if kek, err = keys.LoadFileKEK(cfg.PlatformKEKFile); err != nil {
			return fmt.Errorf("platform KEK: %w", err)
		}
		ring = keys.NewRing(d.Clock)
		_ = d.Registry.Register(prometheus.NewGaugeFunc(prometheus.GaugeOpts{Name: "gitdb_router_session_keys",
			Help: "router_keys this router holds that still verify (design §10.3)."}, func() float64 { return float64(ring.Len()) }))
		refreshRing(ctx, log, pool, kek, ring)
		if d.OnRing != nil {
			d.OnRing(ring)
		}
	}
	gitLis := d.Git
	if gitLis == nil {
		if gitLis, err = net.Listen("tcp", cfg.HTTPSListen); err != nil {
			return fmt.Errorf("listen git: %w", err)
		}
	}
	gitSrv := &http.Server{Handler: rt, ReadHeaderTimeout: 30 * time.Second, ErrorLog: slog.NewLogLogger(log.Handler(), slog.LevelWarn)}
	if cfg.HTTPSCertFile != "" {
		cert, err := tls.LoadX509KeyPair(cfg.HTTPSCertFile, cfg.HTTPSKeyFile)
		if err != nil {
			_ = gitLis.Close()
			return fmt.Errorf("git TLS: %w", err)
		}
		gitSrv.TLSConfig = &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{cert}}
		gitLis = tls.NewListener(gitLis, gitSrv.TLSConfig)
	} else {
		log.WarnContext(ctx, "https_cert_file is not set: serving git over plain HTTP (development only)")
	}

	h := &health{}
	g, gctx := errgroup.WithContext(ctx)
	if err := common(gctx, g, "gitdb-router", instance, cfg.Common, d.Deps, h); err != nil {
		_ = gitLis.Close()
		return err
	}
	g.Go(func() error {
		return serveUntil(gctx, func() error { return gitSrv.Serve(gitLis) }, func(c context.Context) error { return gitSrv.Shutdown(c) })
	})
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
	if ring != nil {
		g.Go(func() error {
			t := d.Clock.NewTicker(time.Minute)
			defer t.Stop()
			for {
				select {
				case <-gctx.Done():
					return nil
				case <-t.Chan():
					refreshRing(gctx, log, pool, kek, ring)
				}
			}
		})
	}
	h.ready.Store(true)
	d.Ready()
	err = g.Wait()
	if ctx.Err() != nil {
		return nil
	}
	return err
}

// newRouter returns the HTTPS front door's handler: the admin API under /api/v1/ and git
// smart HTTP everywhere else, sharing one authenticator and its cache.
func newRouter(cfg config.Router, d RouterDeps, instance string, pool *pgxpool.Pool, reg *transport.Registry) (http.Handler, error) {
	budget := tee.NewBudget(int64(cfg.TeeBufferBudget))
	t, err := tee.New(tee.Config{
		ChunkSize: int(cfg.BulkChunkSize), ReplicaBuffer: int64(cfg.TeeReplicaBuffer),
		DropAfter: cfg.TeeDropAfter.D(), AdmissionWait: cfg.AdmissionWait.D(),
	}, budget)
	if err != nil {
		return nil, err
	}
	as := store.AuthStore{Pool: pool}
	authn := auth.NewAuthenticator(as, cfg.AuthzCacheTTL.D(), d.Clock)
	git := router.New(router.Config{
		ID: instance, Store: store.RouterStore{Pool: pool}, Nodes: reg, Tee: t,
		Auth:  authn,
		Authz: auth.NewAuthorizer(as, cfg.AuthzCacheTTL.D(), d.Clock),
		Clock: d.Clock, Log: d.Log, Registerer: d.Registry,
		WriteQuorum: cfg.WriteQuorum, ApplyTimeout: cfg.ApplyTimeout.D(), ControlTimeout: cfg.ControlRPCTimeout.D(),
		ReadWait: cfg.ReadWait.D(), HeartbeatTTL: cfg.HeartbeatTTL.D(), LocalitySlack: cfg.ReadLocalitySlack,
		MaxPackInputSize: int64(cfg.MaxPackInputSize),
		BreakerFailures:  cfg.BreakerFailures, BreakerCooldown: cfg.BreakerCooldown.D(),
	})
	mux := http.NewServeMux()
	mux.Handle("/api/v1/", adminapi.New(adminapi.Config{
		Store: store.AdminStore{Pool: pool}, Nodes: reg, Auth: authn, Clock: d.Clock, Log: d.Log,
		Replication: cfg.ReplicationFactor, HeartbeatTTL: cfg.HeartbeatTTL.D(), RPCTimeout: cfg.ControlRPCTimeout.D(),
	}))
	mux.Handle("/", git)
	return mux, nil
}

// refreshRing reloads router_keys into ring (M2.C5). On failure the ring keeps its keys: they
// stay valid until their not_after, which is a rotation period away.
func refreshRing(ctx context.Context, log *slog.Logger, pool *pgxpool.Pool, kek keys.KEK, ring *keys.Ring) {
	ks, err := store.LoadRouterKeys(ctx, pool, kek)
	if err != nil {
		if ctx.Err() == nil {
			log.WarnContext(ctx, "router keys refresh", "err", err)
		}
		return
	}
	ring.Set(ks)
}
