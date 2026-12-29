package app

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus"
	"golang.org/x/sync/errgroup"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"

	adminv1 "github.com/hyperspike/gitdb/api/gen/gitdb/admin/v1"
	"github.com/hyperspike/gitdb/internal/adminapi"
	"github.com/hyperspike/gitdb/internal/auth"
	"github.com/hyperspike/gitdb/internal/authzprovider"
	"github.com/hyperspike/gitdb/internal/certs"
	"github.com/hyperspike/gitdb/internal/config"
	"github.com/hyperspike/gitdb/internal/egress"
	"github.com/hyperspike/gitdb/internal/failpoint"
	"github.com/hyperspike/gitdb/internal/keys"
	"github.com/hyperspike/gitdb/internal/router"
	"github.com/hyperspike/gitdb/internal/sshserver"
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
	// SSH is the SSH front door's listener; nil listens on ssh_listen.
	SSH net.Listener
	// API is the public git API's listener; nil listens on api_listen unless it is empty.
	API net.Listener
	// AccessLog receives the read access log; nil writes where access_log says.
	AccessLog io.Writer
}

// openAccessLog returns where access_log sends read access records (M4.O3), and a close
// function. A file is opened for append with mode 0600: the records are Confidential (design
// §11.6). Rotation is the log shipper's, with copytruncate, and so is access_log_retention.
func openAccessLog(dest string) (io.Writer, func() error, error) {
	nop := func() error { return nil }
	switch dest {
	case "", "off":
		return nil, nop, nil
	case "stdout":
		return os.Stdout, nop, nil
	case "stderr":
		return os.Stderr, nop, nil
	}
	f, err := os.OpenFile(dest, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o600) // #nosec G304 -- operator-configured path
	if err != nil {
		return nil, nil, fmt.Errorf("access_log: %w", err)
	}
	if st, err := f.Stat(); err == nil && st.Mode().Perm()&0o077 != 0 {
		_ = f.Close()
		return nil, nil, fmt.Errorf("access_log: %s is accessible by group or others (mode %v); chmod 600 it", dest, st.Mode().Perm())
	}
	return f, f.Close, nil
}

// RouterDialer is the production dialer for a router or reconciler.
func RouterDialer(ctx context.Context, c config.Common, controlTimeout, reconnectMax time.Duration, stream, conn config.Size, rpc *telemetry.RPCMetrics, log *slog.Logger, reg prometheus.Registerer) (transport.Dialer, error) {
	o := tgrpc.ClientOptions{
		ControlTimeout: controlTimeout, ReconnectMax: reconnectMax, BulkStreamWindow: int32Size(stream), BulkConnWindow: int32Size(conn),
		DialOptions: rpc.DialOptions(),
	}
	if files := tlsFiles(ctx, c.TLS, log, reg); !files.Empty() {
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
			out = append(out, transport.NodeAddr{ID: transport.NodeID(r.ID), ControlAddr: r.ControlAddr, BulkAddr: r.BulkAddr, ReadAddr: r.ReadAddr})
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
	if err := checkSecrets(&cfg, cfg.Common, log); err != nil {
		return err
	}

	pool, err := openStore(ctx, cfg.Common, log)
	if err != nil {
		return err
	}
	defer pool.Close()
	if d.Dialer == nil {
		rpc := telemetry.NewRPCMetrics(d.Registry, "client")
		if d.Dialer, err = RouterDialer(ctx, cfg.Common, cfg.ControlRPCTimeout.D(), cfg.ReconnectMax.D(), cfg.BulkStreamWindow, cfg.BulkConnWindow, rpc, log, d.Registry); err != nil {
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

	if d.AccessLog == nil {
		w, closeLog, err := openAccessLog(cfg.AccessLog)
		if err != nil {
			return err
		}
		defer func() { _ = closeLog() }()
		d.AccessLog = w
	}
	rt, err := newRouter(cfg, d, instance, pool, reg)
	if err != nil {
		return err
	}
	if rt.provider != nil {
		defer func() { _ = rt.provider.Close() }()
		watchCtx, stopWatch := context.WithCancel(ctx)
		defer stopWatch()
		go rt.provider.Watch(watchCtx)
	}
	sshSrv, err := newSSH(cfg, d, rt)
	if err != nil {
		return err
	}
	sshLis := d.SSH
	if sshSrv != nil && sshLis == nil {
		if sshLis, err = net.Listen("tcp", cfg.SSHListen); err != nil {
			return fmt.Errorf("listen ssh: %w", err)
		}
	}
	if sshSrv == nil && sshLis != nil {
		_ = sshLis.Close()
	}
	// Connections close lingeringly, so a drained router exits only once its clients have every
	// byte it sent them (lingerListener).
	var lingers []*lingerListener
	if sshLis != nil {
		ll := newLingerListener(sshLis, cfg.DrainTimeout.D())
		sshLis, lingers = ll, append(lingers, ll)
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
	{
		ll := newLingerListener(gitLis, cfg.DrainTimeout.D())
		gitLis, lingers = ll, append(lingers, ll)
	}
	gitSrv := &http.Server{Handler: rt.handler, ReadHeaderTimeout: 30 * time.Second, ErrorLog: slog.NewLogLogger(log.Handler(), slog.LevelWarn)}
	apiLis := d.API
	if apiLis == nil && cfg.APIListen != "" {
		if apiLis, err = net.Listen("tcp", cfg.APIListen); err != nil {
			closeListeners(gitLis, sshLis)
			return fmt.Errorf("listen api: %w", err)
		}
	}
	var apiOpts []grpc.ServerOption // gitdb_api_* metrics come from the router
	if cfg.HTTPSCertFile != "" {
		registerCertExpiry(d.Registry, map[string]string{"https": cfg.HTTPSCertFile})
		// The HTTPS certificate reloads when its files change (design §10.3: routers reload
		// on change without restarting).
		reloads := tlsReloads(d.Registry)
		src, err := certs.Load(certs.Files{CertFile: cfg.HTTPSCertFile, KeyFile: cfg.HTTPSKeyFile}, certs.Options{Watch: ctx,
			OnError: func(err error) {
				reloads.WithLabelValues("https", "error").Inc()
				log.Error("HTTPS certificate files changed but could not be loaded; keeping the previous certificate", "err", err)
			},
			OnReload: func() {
				reloads.WithLabelValues("https", "ok").Inc()
				log.Info("HTTPS certificate reloaded", "cert_file", cfg.HTTPSCertFile)
			},
		})
		if err != nil {
			closeListeners(gitLis, sshLis, apiLis)
			return fmt.Errorf("git TLS: %w", err)
		}
		gitSrv.TLSConfig = &tls.Config{MinVersion: tls.VersionTLS12,
			GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) { return src.Certificate(), nil }}
		gitLis = tls.NewListener(gitLis, gitSrv.TLSConfig)
		apiOpts = append(apiOpts, grpc.Creds(credentials.NewTLS(&tls.Config{MinVersion: tls.VersionTLS12,
			GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) { return src.Certificate(), nil }})))
	} else {
		log.WarnContext(ctx, "https_cert_file is not set: serving git over plain HTTP (development only)")
	}

	var apiSrv *grpc.Server
	if apiLis != nil {
		apiSrv = rt.git.NewAPIServer(apiOpts...)
		adminv1.RegisterAdminServiceServer(apiSrv, &adminapi.GRPC{API: rt.admin, Authenticate: rt.git.AuthenticateAdmin})
	}

	// Everything but the front doors runs on runCtx, which outlives ctx by the drain: metrics,
	// /readyz, PostgreSQL and the caches keep working for the connections still finishing.
	runCtx, stopRun := context.WithCancel(context.WithoutCancel(ctx))
	defer stopRun()
	h := &health{}
	dr := &drain{pool: pool, grace: cfg.ReadyPGGrace.D(), endStreams: rt.git.EndStreams}
	h.check = dr.ready
	g, gctx := errgroup.WithContext(runCtx)
	if err := common(gctx, g, "gitdb-router", instance, cfg.Common, d.Deps, h); err != nil {
		closeListeners(gitLis, sshLis, apiLis)
		return err
	}
	g.Go(func() error { dr.pingPG(gctx); return nil })
	g.Go(func() error {
		if err := gitSrv.Serve(gitLis); !errors.Is(err, http.ErrServerClosed) {
			return err
		}
		return nil
	})
	if sshSrv != nil {
		g.Go(func() error { return sshSrv.Serve(sshLis) })
	}
	if apiSrv != nil {
		g.Go(func() error { return apiSrv.Serve(apiLis) })
	}
	g.Go(func() error {
		defer stopRun()
		dr.run(ctx, gctx, log, cfg.DrainDelay.D(), cfg.DrainTimeout.D(), gitSrv, sshSrv, apiSrv, lingers)
		return nil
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
	// Cache invalidation (design §11.4): one LISTEN connection; a reconnect flushes (F31).
	authzEvents := prometheus.NewCounter(prometheus.CounterOpts{Name: "gitdb_authz_notifications_total",
		Help: "gitdb_authz notifications received (design §11.4)."})
	authzConnects := prometheus.NewCounter(prometheus.CounterOpts{Name: "gitdb_authz_listen_connects_total",
		Help: "Times the authz LISTEN connection (re)connected; each flushes the auth caches."})
	if d.Registry != nil {
		d.Registry.MustRegister(authzEvents, authzConnects)
		cache := func(name, help string, stats func() (int64, int64), hit bool) prometheus.Collector {
			return prometheus.NewCounterFunc(prometheus.CounterOpts{Name: name, Help: help}, func() float64 {
				h, m := stats()
				if hit {
					return float64(h)
				}
				return float64(m)
			})
		}
		d.Registry.MustRegister(
			cache("gitdb_authn_cache_hits_total", "Token authentications answered from the cache.", rt.authn.CacheStats, true),
			cache("gitdb_authn_cache_misses_total", "Token authentications that read PostgreSQL.", rt.authn.CacheStats, false),
			cache("gitdb_authz_cache_hits_total", "Role checks answered from the cache.", rt.authz.CacheStats, true),
			cache("gitdb_authz_cache_misses_total", "Role checks that called gitdb_effective_role.", rt.authz.CacheStats, false))
	}
	listener := &store.AuthzListener{Pool: pool, Log: log,
		OnEvent: func(ev auth.AuthzEvent) {
			authzEvents.Inc()
			rt.authn.Invalidate(ev)
			rt.authz.Invalidate(ev)
			if rt.provider != nil && ev.Table == "principals" {
				rt.provider.ForgetName(ev.Principal)
			}
		},
		OnConnect: func() {
			authzConnects.Inc()
			rt.authn.Flush()
			rt.authz.Flush()
			if rt.provider != nil {
				rt.provider.ForgetName(0)
			}
		},
	}
	g.Go(func() error { return listener.Run(failpoint.WithScope(gctx, instance)) })
	// Event streams wake on commits (M5.E1); a reconnect wakes them too, for missed ones.
	refLog := &store.RefLogListener{Pool: pool, Log: log, Wake: rt.git.RefLogCommitted}
	g.Go(func() error { return refLog.Run(gctx) })
	if cfg.GitAccess {
		// The writer runs on runCtx, so the drain's last exchanges are written too.
		gitAccess := &store.GitAccessListener{Pool: pool, Log: log, Wake: rt.git.GitAccessCommitted}
		g.Go(func() error { return gitAccess.Run(gctx) })
		g.Go(func() error { rt.git.RunGitAccess(gctx); return nil })
	}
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

// drain is the router's readiness and graceful stop (design §10.3).
type drain struct {
	pool  *pgxpool.Pool
	grace time.Duration
	// endStreams ends the API's event streams, which never end on their own (M5.E1).
	endStreams func()
	draining   atomic.Bool
	lastPG     atomic.Int64 // unix nanos of the last successful ping
}

// ready is /readyz's extra check: not draining, and PostgreSQL reached within ready_pg_grace,
// so a short blip or a Patroni failover doesn't pull every router at once.
func (d *drain) ready() bool {
	return !d.draining.Load() && time.Since(time.Unix(0, d.lastPG.Load())) <= d.grace
}

// pingPG keeps lastPG fresh. It uses the real clock: readiness is for the front door.
func (d *drain) pingPG(ctx context.Context) {
	t := time.NewTicker(max(d.grace/5, 100*time.Millisecond))
	defer t.Stop()
	for {
		pctx, cancel := context.WithTimeout(ctx, d.grace)
		if d.pool.Ping(pctx) == nil {
			d.lastPG.Store(time.Now().UnixNano())
		}
		cancel()
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// run waits for ctx (a stop) or gctx (a failure elsewhere). A stop drains: /readyz fails, the
// listeners stay open for delay while the front door notices, then HTTP finishes its current
// requests (closing their connections) and SSH its running commands, and the clients read the
// last of what was sent, all within timeout; what is left is closed. A kill (ErrKilled) or a failure closes everything at once.
func (d *drain) run(ctx, gctx context.Context, log *slog.Logger, delay, timeout time.Duration, git *http.Server, ssh *sshserver.Server,
	api *grpc.Server, lingers []*lingerListener) {
	closeNow := func() {
		_ = git.Close()
		if api != nil {
			api.Stop()
		}
		if ssh != nil {
			sctx, cancel := context.WithCancel(context.Background())
			cancel()
			_ = ssh.Shutdown(sctx)
		}
	}
	select {
	case <-gctx.Done():
		closeNow()
		return
	case <-ctx.Done():
	}
	if errors.Is(context.Cause(ctx), ErrKilled) {
		closeNow()
		return
	}
	d.draining.Store(true)
	log.Info("draining", "drain_delay", delay, "drain_timeout", timeout)
	select {
	case <-time.After(delay):
	case <-gctx.Done():
	}
	sctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	var wg sync.WaitGroup
	wg.Go(func() { _ = git.Shutdown(sctx) })
	if ssh != nil {
		wg.Go(func() { _ = ssh.Shutdown(sctx) })
	}
	if api != nil {
		if d.endStreams != nil {
			d.endStreams()
		}
		wg.Go(func() {
			done := make(chan struct{})
			go func() { api.GracefulStop(); close(done) }()
			select {
			case <-done:
			case <-sctx.Done():
				api.Stop()
			}
		})
	}
	wg.Wait()
	if sctx.Err() != nil {
		log.Warn("drain_timeout reached; closing the connections left (F28)")
	}
	closeNow()
	// The servers are done, but their last bytes may still be on their way to slow clients:
	// wait, within drain_timeout, until each client has closed its side.
	for _, l := range lingers {
		if l.wait(sctx) != nil {
			log.Warn("drain_timeout reached while clients were still reading; cutting them (F28)")
			break
		}
	}
	for _, l := range lingers {
		_ = l.wait(sctx) // cut the rest at once if the deadline passed
	}
	log.Info("drained")
}

// frontDoor is what the router serves: handler is the HTTPS front door (the admin API under
// /api/v1/ and git smart HTTP everywhere else); git and authn are shared with SSH, so both
// front doors use one authenticator and its cache.
type frontDoor struct {
	handler http.Handler
	git     *router.Router
	authn   *auth.Authenticator
	authz   *auth.Authorizer
	// provider is the forge's AuthzProvider (M5.A1), nil without one.
	provider *authzprovider.Client
	// admin is the REST admin API, also served over gRPC as AdminService.
	admin *adminapi.API
}

// newSSH returns the SSH front door, or nil when no host keys are configured.
func newSSH(cfg config.Router, d RouterDeps, fd frontDoor) (*sshserver.Server, error) {
	if cfg.SSHHostKeyFiles == "" || (cfg.SSHListen == "" && d.SSH == nil) {
		if cfg.SSHListen != "" {
			d.Log.Warn("ssh_host_key_files is not set: not serving SSH")
		}
		return nil, nil
	}
	hostKeys, err := sshserver.LoadHostKeys(splitList(cfg.SSHHostKeyFiles))
	if err != nil {
		return nil, err
	}
	announce, err := sshserver.LoadHostKeys(splitList(cfg.SSHAnnounceKeyFiles))
	if err != nil {
		return nil, err
	}
	return sshserver.New(sshserver.Config{
		HostKeys: hostKeys, Announce: announce, Auth: fd.authn, Handler: sshHandler{fd.git},
		Log: d.Log, Clock: d.Clock, ClockSkew: cfg.ClockSkew.D(), Registerer: d.Registry,
	})
}

func splitList(s string) []string {
	var out []string
	for f := range strings.SplitSeq(s, ",") {
		if f = strings.TrimSpace(f); f != "" {
			out = append(out, f)
		}
	}
	return out
}

// sshHandler adapts the router to sshserver.Handler.
type sshHandler struct{ r *router.Router }

func (h sshHandler) ServeGit(ctx context.Context, req sshserver.Request, rw io.ReadWriter, stderr io.Writer) int {
	if req.Service == sshserver.LFSAuthenticate {
		return h.r.ServeLFSAuthenticate(ctx, req.Path, req.Operation, req.Principal, rw, stderr)
	}
	return h.r.ServeSSH(ctx, req.Service, req.Path, req.GitProtocol, req.Principal, rw, stderr)
}

func newRouter(cfg config.Router, d RouterDeps, instance string, pool *pgxpool.Pool, reg *transport.Registry) (frontDoor, error) {
	budget := tee.NewBudget(int64(cfg.TeeBufferBudget))
	t, err := tee.New(tee.Config{
		ChunkSize: int(cfg.BulkChunkSize), ReplicaBuffer: int64(cfg.TeeReplicaBuffer),
		DropAfter: cfg.TeeDropAfter.D(), AdmissionWait: cfg.AdmissionWait.D(),
	}, budget)
	if err != nil {
		return frontDoor{}, err
	}
	as := store.AuthStore{Pool: pool}
	authn := auth.NewAuthenticator(as, cfg.AuthzCacheTTL.D(), d.Clock)
	authn.SetLimiter(auth.NewFailureLimiter(cfg.AuthFailureBurst, cfg.AuthFailureRefill.D(), d.Clock))
	authn.SetFederation(&auth.Federation{
		Store:     as,
		Keys:      &auth.KeySets{Client: &http.Client{Timeout: 10 * time.Second}, Refresh: cfg.JWKSRefresh.D(), Clock: d.Clock},
		ClockSkew: cfg.ClockSkew.D(), MaxTTL: cfg.FederatedTokenMaxTTL.D(),
	})
	authz := auth.NewAuthorizer(as, cfg.AuthzCacheTTL.D(), d.Clock)
	provider, err := dialAuthzProvider(cfg, d, as.PrincipalName)
	if err != nil {
		return frontDoor{}, err
	}
	var accessLog *slog.Logger
	if d.AccessLog != nil {
		accessLog = telemetry.NewAccessLogger("gitdb-router", instance, d.AccessLog)
	}
	readOnly := store.NewReadOnlyCache(pool, 2*time.Second)
	cfgR := router.Config{
		ID: instance, Store: store.RouterStore{Pool: pool}, Nodes: reg, Tee: t,
		Auth:  authn,
		Authz: authz,
		Clock: d.Clock, Log: d.Log, Registerer: d.Registry, AccessLog: accessLog,
		WriteQuorum: cfg.WriteQuorum, ApplyTimeout: cfg.ApplyTimeout.D(), HookTimeout: cfg.HookTimeout.D(), ControlTimeout: cfg.ControlRPCTimeout.D(),
		ReadWait: cfg.ReadWait.D(), HeartbeatTTL: cfg.HeartbeatTTL.D(), LocalitySlack: cfg.ReadLocalitySlack,
		MaxPackInputSize: int64(cfg.MaxPackInputSize),
		BreakerFailures:  cfg.BreakerFailures, BreakerCooldown: cfg.BreakerCooldown.D(),
		GitAccess: cfg.GitAccess, ChallengeHold: cfg.GitAccessChallengeHold.D(),
		ReadOnly: readOnly.ReadOnly,
	}
	if provider != nil {
		cfgR.Provider = provider
	}
	if cfgR.TrustedProxies, err = egress.ParsePrefixes(cfg.TrustedProxies); err != nil {
		return frontDoor{}, fmt.Errorf("trusted_proxies: %w", err)
	}
	git := router.New(cfgR)
	mux := http.NewServeMux()
	var signer keys.Signer
	if cfg.SigningKeys != "" {
		if signer, err = keys.ParseSigner(cfg.SigningKeys, cfg.SigningTokenFile); err != nil {
			return frontDoor{}, fmt.Errorf("signing_keys: %w", err)
		}
	}
	admin := adminapi.New(adminapi.Config{
		Store: store.AdminStore{Pool: pool}, Nodes: reg, Auth: authn, Clock: d.Clock, Log: d.Log,
		Replication: cfg.ReplicationFactor, HeartbeatTTL: cfg.HeartbeatTTL.D(), RPCTimeout: cfg.ControlRPCTimeout.D(), SessionTTL: cfg.SessionTTL.D(),
		Signer: signer, ReadOnly: readOnly.ReadOnly, SchemaVersion: store.SchemaVersion,
	})
	mux.Handle("/api/v1/", admin)
	mux.Handle("/", git)
	return frontDoor{handler: mux, git: git, authn: authn, authz: authz, provider: provider, admin: admin}, nil
}

// dialAuthzProvider connects to the configured AuthzProvider (M5.A1), or returns nil. Plaintext
// is allowed only over a unix socket: authorization answers must not be forgeable on the wire.
func dialAuthzProvider(cfg config.Router, d RouterDeps, names func(context.Context, int64) (string, error)) (*authzprovider.Client, error) {
	if cfg.AuthzProviderAddr == "" {
		return nil, nil
	}
	var tls credentials.TransportCredentials
	switch {
	case cfg.AuthzProviderCAFile != "":
		var err error
		if tls, err = credentials.NewClientTLSFromFile(cfg.AuthzProviderCAFile, ""); err != nil {
			return nil, fmt.Errorf("authz provider: %w", err)
		}
	case !strings.HasPrefix(cfg.AuthzProviderAddr, "unix:"):
		return nil, fmt.Errorf("authz provider %q: set authz_provider_ca_file, or use a unix socket", cfg.AuthzProviderAddr)
	}
	c, err := authzprovider.Dial(cfg.AuthzProviderAddr, tls, authzprovider.Options{
		Timeout: cfg.AuthzProviderTimeout.D(), MaxTTL: cfg.AuthzProviderMaxTTL.D(), Clock: d.Clock, Log: d.Log, Names: names})
	if err != nil {
		return nil, err
	}
	_ = d.Registry.Register(prometheus.NewCounterFunc(prometheus.CounterOpts{Name: "gitdb_router_authz_provider_cache_hits_total",
		Help: "AuthzProvider answers served from the router's cache (M5.A1)."}, func() float64 { return float64(c.Hits.Load()) }))
	_ = d.Registry.Register(prometheus.NewCounterFunc(prometheus.CounterOpts{Name: "gitdb_router_authz_provider_calls_total",
		Help: "AuthzProvider Check calls (M5.A1)."}, func() float64 { return float64(c.Calls.Load()) }))
	_ = d.Registry.Register(prometheus.NewCounterFunc(prometheus.CounterOpts{Name: "gitdb_router_authz_provider_errors_total",
		Help: "AuthzProvider calls that failed; past the cache, these fail closed (M5.A1)."}, func() float64 { return float64(c.Errors.Load()) }))
	_ = d.Registry.Register(prometheus.NewCounterFunc(prometheus.CounterOpts{Name: "gitdb_router_authz_provider_exchanges_counted_total",
		Help: "Exchanges the AuthzProvider was asked to count (CountExchange), for answers that asked for it."}, func() float64 { return float64(c.Counts.Load()) }))
	return c, nil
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

func closeListeners(ls ...net.Listener) {
	for _, l := range ls {
		if l != nil {
			_ = l.Close()
		}
	}
}
