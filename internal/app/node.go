package app

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"golang.org/x/sync/errgroup"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"

	"github.com/hyperspike/gitdb/internal/config"
	"github.com/hyperspike/gitdb/internal/egress"
	"github.com/hyperspike/gitdb/internal/gitapi"
	"github.com/hyperspike/gitdb/internal/gitexec"
	"github.com/hyperspike/gitdb/internal/keys"
	"github.com/hyperspike/gitdb/internal/node"
	"github.com/hyperspike/gitdb/internal/policyhook"
	"github.com/hyperspike/gitdb/internal/scan"
	"github.com/hyperspike/gitdb/internal/store/db"
	"github.com/hyperspike/gitdb/internal/telemetry"
	"github.com/hyperspike/gitdb/internal/transport"
	tgrpc "github.com/hyperspike/gitdb/internal/transport/grpc"
)

// NodeDeps are the node's extra dependencies.
type NodeDeps struct {
	Deps
	// Handler serves the node API; nil runs the real node (node.Node).
	Handler transport.NodeServer
	// Control and Bulk are the node's listeners; nil listens on the configured addresses.
	Control, Bulk net.Listener
	// Read is the public API's read listener (M5.R1); nil listens on read_listen, unless
	// that is empty.
	Read net.Listener
	// Dialer connects to sibling nodes for healing; nil uses gRPC with the configured TLS.
	Dialer transport.Dialer
}

// peers is the node's registry of siblings. Heal names a sibling the reconciler just chose,
// so an unknown id triggers one refresh before giving up.
type peers struct {
	reg *transport.Registry
}

func (p peers) Get(id transport.NodeID) (transport.NodeClient, error) {
	cl, err := p.reg.Get(id)
	if errors.Is(err, transport.ErrUnknownNode) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if rerr := p.reg.Refresh(ctx); rerr != nil {
			return nil, errors.Join(err, rerr)
		}
		cl, err = p.reg.Get(id)
	}
	return cl, err
}

// RunNode runs gitdb-node until ctx ends (design §3, §7.1, §10.1): it registers in the nodes
// table, heartbeats, and serves the control and bulk listeners.
func RunNode(ctx context.Context, cfg config.Node, d NodeDeps) error {
	instance := instanceName(cfg.Common, cfg.NodeID)
	d.defaults("gitdb-node", instance, cfg.Common)
	log := d.Log
	if err := checkSecrets(&cfg, cfg.Common, log); err != nil {
		if d.Control != nil {
			_ = d.Control.Close()
		}
		if d.Bulk != nil {
			_ = d.Bulk.Close()
		}
		return err
	}
	ctl, bulk := d.Control, d.Bulk
	var err error
	if ctl == nil {
		if ctl, err = net.Listen("tcp", cfg.ControlListen); err != nil {
			return fmt.Errorf("listen control: %w", err)
		}
	}
	if bulk == nil {
		if bulk, err = net.Listen("tcp", cfg.BulkListen); err != nil {
			_ = ctl.Close()
			return fmt.Errorf("listen bulk: %w", err)
		}
	}
	readL := d.Read
	if readL == nil && cfg.ReadListen != "" {
		if readL, err = net.Listen("tcp", cfg.ReadListen); err != nil {
			_, _ = ctl.Close(), bulk.Close()
			return fmt.Errorf("listen read: %w", err)
		}
	}
	closeReadL := func() {
		if readL != nil {
			_ = readL.Close()
		}
	}
	defer closeReadL()
	if cfg.Profile == config.ProfileSingleNode {
		log.WarnContext(ctx, "single-node mode: this node holds the only replica of every repo; losing its disk loses every push since the last backup (the RPO is backup_interval)",
			"data_dir", cfg.DataDir)
	}
	if fs, err := node.FSType(cfg.DataDir); err == nil && fs != "xfs" {
		log.WarnContext(ctx, "data_dir is not on XFS; production nodes should use XFS (design §3)",
			"data_dir", cfg.DataDir, "fs", fs)
	}
	advertise := func(configured string, l net.Listener) string {
		if configured != "" {
			return configured
		}
		return l.Addr().String()
	}

	pool, err := openStore(ctx, cfg.Common, log)
	if err != nil {
		_, _ = ctl.Close(), bulk.Close()
		return err
	}
	defer pool.Close()
	if err := checkNodeIdentity(ctx, pool, cfg.NodeID); err != nil {
		_, _ = ctl.Close(), bulk.Close()
		return err
	}

	rpc := telemetry.NewRPCMetrics(d.Registry, "server")
	opts := tgrpc.ServerOptions{
		BulkStreamWindow: int32Size(cfg.BulkStreamWindow), BulkConnWindow: int32Size(cfg.BulkConnWindow),
		Options: rpc.ServerOptions(),
	}
	if files := tlsFiles(ctx, cfg.TLS, log, d.Registry); !files.Empty() {
		opts.TrustDomain = cfg.TLS.TrustDomain
		if opts.TLS, err = tgrpc.ServerTLS(files); err != nil {
			_, _ = ctl.Close(), bulk.Close()
			return err
		}
	}
	if d.Dialer == nil {
		rpc := telemetry.NewRPCMetrics(d.Registry, "peer")
		if d.Dialer, err = RouterDialer(ctx, cfg.Common, cfg.ControlRPCTimeout.D(), cfg.ReconnectMax.D(), cfg.BulkStreamWindow, cfg.BulkConnWindow, rpc, log, d.Registry); err != nil {
			_, _ = ctl.Close(), bulk.Close()
			return err
		}
	}
	reg := transport.NewRegistry(NodeSource(pool), d.Dialer)
	defer func() { _ = reg.Close() }()
	var sweep func(context.Context, time.Duration) (int, error)
	var recoverRepos func(context.Context) error
	var maintLoop func(context.Context) error
	var checkDisk func(context.Context) error
	var checkReplicas func(context.Context) (int, error)
	var readSrv *grpc.Server
	load := func() (int32, int32) { return 0, 0 }
	if d.Handler == nil {
		cgroups := map[gitexec.Class]string{}
		if cfg.ReadCgroup != "" {
			if gitexec.CgroupsAvailable(cfg.ReadCgroup) {
				cgroups[gitexec.Read] = cfg.ReadCgroup
			} else {
				log.WarnContext(ctx, "read_cgroup is not a usable cgroup v2 directory; API reads run under nice", "read_cgroup", cfg.ReadCgroup)
			}
		}
		git, err := gitexec.New(ctx, gitexec.Options{Home: filepath.Join(cfg.DataDir, "home"), Nice: true, MaintThreads: cfg.MaintPackThreads, Cgroups: cgroups})
		if err != nil {
			_, _ = ctl.Close(), bulk.Close()
			return err
		}
		var policy node.PolicyHook
		if cfg.PolicyHookAddr != "" {
			var tls credentials.TransportCredentials
			if cfg.PolicyHookCAFile != "" {
				if tls, err = credentials.NewClientTLSFromFile(cfg.PolicyHookCAFile, ""); err != nil {
					_, _ = ctl.Close(), bulk.Close()
					return fmt.Errorf("policy hook: %w", err)
				}
			}
			hook, err := policyhook.Dial(cfg.PolicyHookAddr, tls)
			if err != nil {
				_, _ = ctl.Close(), bulk.Close()
				return err
			}
			defer func() { _ = hook.Close() }()
			policy = hook
		}
		scanner, err := newScanner(cfg, log)
		if err != nil {
			_, _ = ctl.Close(), bulk.Close()
			return err
		}
		objects, err := openObjects(cfg.ObjectStore)
		if err != nil {
			_, _ = ctl.Close(), bulk.Close()
			return err
		}
		n, err := node.New(node.Config{
			ID: transport.NodeID(cfg.NodeID), DataDir: cfg.DataDir, Git: git, Log: log,
			Store:          newNodeStore(db.New(pool), cfg.NodeID).withViolations(d.Registry, log),
			PrepareWorkers: cfg.PrepareWorkersPerDisk, MaxInputSize: int64(cfg.MaxPackInputSize),
			MirrorMaxInputSize: int64(cfg.MirrorMaxInputSize),
			Peers:              peers{reg: reg}, Policy: policy, Scanner: scanner,
			Maint:   node.MaintConfig{Workers: cfg.MaintWorkersPerDisk, PruneGrace: cfg.PruneGrace.D(), Clock: d.Clock},
			Objects: objects,
			OnScan:  scanMetrics(d.Registry),
		})
		if err != nil {
			_, _ = ctl.Close(), bulk.Close()
			return err
		}
		v := git.Version()
		log.InfoContext(ctx, "git ready", "version", fmt.Sprintf("%d.%d.%d", v[0], v[1], v[2]))
		d.Handler, load, sweep, recoverRepos, maintLoop, checkDisk = n, n.Load, n.SweepIncoming, n.Recover, n.RunMaintenanceLoop, n.CheckDisk
		if readL != nil {
			signer, err := nodeSigner(ctx, log, cfg)
			if err != nil {
				_, _ = ctl.Close(), bulk.Close()
				return err
			}
			policy, secrets, err := nodeMirrors(cfg)
			if err != nil {
				_, _ = ctl.Close(), bulk.Close()
				return err
			}
			unsigned := prometheus.NewCounter(prometheus.CounterOpts{Name: "gitdb_commits_unsigned_total",
				Help: "Commits and tags API writes made unsigned because signing failed (signing_mode best_effort, M6.G1)."})
			d.Registry.MustRegister(unsigned)
			api, err := gitapi.New(gitapi.Config{Repos: n, Git: git, Log: log, Concurrency: cfg.ReadConcurrency,
				Timeout: cfg.ReadTimeout.D(), ArchiveDir: filepath.Join(cfg.DataDir, "cache", "archives"),
				ArchiveCacheBytes: int64(cfg.ArchiveCacheSize), ScratchDir: filepath.Join(cfg.DataDir, "scratch"),
				Scope: cfg.NodeID, Signer: signer, SigningBestEffort: cfg.SigningMode == "best_effort", OnUnsigned: unsigned.Inc,
				SigningFormat:     cfg.SigningFormat,
				MirrorConcurrency: cfg.MirrorConcurrency, MirrorTimeout: cfg.MirrorTimeout.D(),
				MirrorMaxTimeout: cfg.MirrorMaxTimeout.D(), MirrorMaxInputSize: int64(cfg.MirrorMaxInputSize), Egress: policy,
				Secrets: secrets, SecretPrefix: cfg.MirrorSecretPrefix})
			if err != nil {
				_, _ = ctl.Close(), bulk.Close()
				return err
			}
			readSrv = tgrpc.NewReadServer(api.Register, opts)
		}
		checkReplicas = n.CheckReplicas
		d.Registry.MustRegister(
			prometheus.NewGaugeFunc(prometheus.GaugeOpts{Name: "gitdb_node_quarantine_bytes",
				Help: "Bytes in incoming/: quarantined packs of txns not yet promoted or swept (design §13)."},
				func() float64 { return float64(n.QuarantineBytes()) }),
			prometheus.NewGaugeFunc(prometheus.GaugeOpts{Name: "gitdb_node_prepare_queue_depth",
				Help: "Prepares and restores waiting for a prepare worker: the node's bulk queue."},
				func() float64 { _, q := n.Load(); return float64(q) }),
			prometheus.NewGaugeFunc(prometheus.GaugeOpts{Name: "gitdb_node_upload_packs_active",
				Help: "Clones and fetches the node is serving."},
				func() float64 { a, _ := n.Load(); return float64(a) }),
			prometheus.NewGaugeFunc(prometheus.GaugeOpts{Name: "gitdb_node_replicas_missing",
				Help: "Replicas PostgreSQL says this node holds that its last check found missing from disk (stamped lost)."},
				func() float64 { return float64(n.MissingReplicas()) }),
			prometheus.NewGaugeFunc(prometheus.GaugeOpts{Name: "gitdb_node_quarantined_repos",
				Help: "Repo directories in quarantine/repos: found on disk but made for another repo (another database, or an id reused after PITR), so never served. Alert on any."},
				func() float64 { return float64(n.Quarantined()) }))
	}
	srv := tgrpc.NewServer(d.Handler, opts)

	hb := &node.Heartbeater{
		ID: cfg.NodeID, ControlAddr: advertise(cfg.ControlAdvertise, ctl), BulkAddr: advertise(cfg.BulkAdvertise, bulk),
		ReadAddr: readAdvertise(cfg.ReadAdvertise, readL, readSrv),
		Zone:     cfg.Zone, Host: cfg.Host,
		Store: db.New(pool), Clock: d.Clock, Interval: cfg.HeartbeatInterval.D(), Log: log,
		Load: func() (node.Load, error) {
			l, err := node.DiskLoad(cfg.DataDir)
			l.ActiveUploadPacks, l.BulkQueueLen = load()
			return l, err
		},
	}
	if checkDisk != nil {
		if err := checkDisk(ctx); err != nil {
			_, _ = ctl.Close(), bulk.Close()
			return err
		}
	}
	state, err := hb.Register(ctx)
	if err != nil {
		_, _ = ctl.Close(), bulk.Close()
		return err
	}
	log.InfoContext(ctx, "node registered", "node_id", cfg.NodeID, "state", state,
		"control_addr", hb.ControlAddr, "bulk_addr", hb.BulkAddr)

	h := &health{}
	g, gctx := errgroup.WithContext(ctx)
	if err := common(gctx, g, "gitdb-node", instance, cfg.Common, d.Deps, h); err != nil {
		_, _ = ctl.Close(), bulk.Close()
		return err
	}
	g.Go(func() error { return srv.Serve(ctl, bulk) })
	if readSrv != nil {
		l := readL
		readL = nil // Serve closes it
		g.Go(func() error { return readSrv.Serve(l) })
	}
	g.Go(func() error {
		<-gctx.Done()
		if errors.Is(context.Cause(ctx), ErrKilled) {
			srv.Stop() // a crash: drop connections, no drain
			if readSrv != nil {
				readSrv.Stop()
			}
		} else {
			srv.GracefulStop()
			if readSrv != nil {
				readSrv.GracefulStop()
			}
		}
		return nil
	})
	g.Go(func() error { return hb.Run(gctx) })
	if maintLoop != nil {
		g.Go(func() error { return maintLoop(gctx) })
	}
	if recoverRepos != nil {
		// Restart recovery in the background; Apply and UploadPack check a repo on first use.
		g.Go(func() error { _ = recoverRepos(gctx); return nil })
	}
	if sweep != nil {
		g.Go(func() error {
			t := d.Clock.NewTicker(cfg.IncomingSweepInterval.D())
			defer t.Stop()
			for {
				select {
				case <-gctx.Done():
					return nil
				case <-t.Chan():
					// A transaction's directory must outlive the slowest Prepare's start.
					if _, err := sweep(gctx, time.Minute); err != nil && gctx.Err() == nil {
						log.WarnContext(gctx, "incoming sweep failed", "err", err)
					}
				}
			}
		})
	}
	if checkReplicas != nil {
		g.Go(func() error {
			t := d.Clock.NewTicker(cfg.ReplicaCheckInterval.D())
			defer t.Stop()
			for {
				select {
				case <-gctx.Done():
					return nil
				case <-t.Chan():
					if _, err := checkReplicas(gctx); err != nil && gctx.Err() == nil {
						log.WarnContext(gctx, "replica check failed", "err", err)
					}
				}
			}
		})
	}
	h.ready.Store(true)
	d.Ready()
	err = g.Wait()
	log.InfoContext(context.WithoutCancel(ctx), "node stopped", "err", err)
	if ctx.Err() != nil {
		return nil // a requested stop
	}
	return err
}

// readAdvertise is the read listener's address for the nodes row, empty when the node serves
// no reads (no listener, or a test handler without the API).
func readAdvertise(configured string, l net.Listener, srv *grpc.Server) string {
	if l == nil || srv == nil {
		return ""
	}
	if configured != "" {
		return configured
	}
	return l.Addr().String()
}

// newScanner builds the secret scanner (design §11.9), or nil when it's turned off.
func newScanner(cfg config.Node, log *slog.Logger) (*scan.Scanner, error) {
	if cfg.SecretScanDisabled {
		log.Warn("secret scanning is off")
		return nil, nil
	}
	engine, err := scan.Default()
	if err != nil {
		return nil, err
	}
	var key [32]byte
	if cfg.SecretFindingKeyFile != "" {
		b, err := os.ReadFile(cfg.SecretFindingKeyFile)
		if err != nil {
			return nil, fmt.Errorf("secret_finding_key_file: %w", err)
		}
		if len(b) < 32 {
			return nil, fmt.Errorf("secret_finding_key_file: want at least 32 bytes, got %d", len(b))
		}
		key = sha256.Sum256(append([]byte("gitdb secret finding fingerprint\x00"), b...))
	} else {
		log.Warn("secret_finding_key_file is unset: finding fingerprints use a random key and won't match across nodes or restarts")
		if _, err := rand.Read(key[:]); err != nil {
			return nil, err
		}
	}
	return &scan.Scanner{Engine: engine, Key: key[:], Limits: scan.Limits{
		MaxBlob: int64(cfg.SecretScanMaxBlob), MaxPaths: cfg.SecretScanMaxPaths, MaxLines: cfg.SecretScanMaxLines,
		Budget: cfg.SecretScanBudget.D(),
	}}, nil
}

// scanMetrics records each push's secret scan (design §13: duration, skips, findings).
func scanMetrics(reg prometheus.Registerer) func(time.Duration, string, int) {
	took := prometheus.NewHistogram(prometheus.HistogramOpts{Name: "gitdb_secret_scan_seconds",
		Help:    "Secret scan of a push's new blobs, up to secret_scan_budget.",
		Buckets: prometheus.ExponentialBucketsRange(0.001, 30, 16)})
	skips := prometheus.NewCounterVec(prometheus.CounterOpts{Name: "gitdb_secret_scan_skips_total",
		Help: "Pushes whose scan stopped early, by reason; the reconciler rescans them (design §11.9)."}, []string{"reason"})
	findings := prometheus.NewCounter(prometheus.CounterOpts{Name: "gitdb_secret_scan_findings_total",
		Help: "Findings in pushed blobs, before the protection level decides what they mean."})
	reg.MustRegister(took, skips, findings)
	return func(d time.Duration, skipped string, n int) {
		took.Observe(d.Seconds())
		if skipped != "" {
			skips.WithLabelValues(skipped).Inc()
		}
		findings.Add(float64(n))
	}
}

// nodeMirrors is the node's egress policy and credential store for mirrors (M6.X1).
func nodeMirrors(cfg config.Node) (egress.Policy, keys.Secrets, error) {
	var p egress.Policy
	var err error
	if p.Allow, err = egress.ParsePrefixes(cfg.MirrorAllow); err != nil {
		return p, nil, fmt.Errorf("mirror_allow: %w", err)
	}
	if p.Deny, err = egress.ParsePrefixes(cfg.MirrorDeny); err != nil {
		return p, nil, fmt.Errorf("mirror_deny: %w", err)
	}
	p.AllowHTTP = cfg.MirrorAllowHTTP
	for f := range strings.SplitSeq(cfg.MirrorPorts, ",") {
		if f = strings.TrimSpace(f); f == "" {
			continue
		}
		n, err := strconv.Atoi(f)
		if err != nil || n <= 0 || n > 65535 {
			return p, nil, fmt.Errorf("mirror_ports: %q is not a port", f)
		}
		p.Ports = append(p.Ports, n)
	}
	if cfg.MirrorSecrets == "" {
		return p, nil, nil
	}
	if cfg.MirrorSecretPrefix == "" {
		return p, nil, errors.New("mirror_secrets needs mirror_secret_prefix: the only path credential references may name")
	}
	s, err := keys.ParseSecrets(cfg.MirrorSecrets, cfg.MirrorSecretsTokenFile)
	if err != nil {
		return p, nil, fmt.Errorf("mirror_secrets: %w", err)
	}
	return p, s, nil
}

// nodeSigner is the node's signer for API writes (M6.G1), or nil when signing_keys is empty.
func nodeSigner(ctx context.Context, log *slog.Logger, cfg config.Node) (keys.Signer, error) {
	switch cfg.SigningMode {
	case "required", "best_effort":
	default:
		return nil, fmt.Errorf("signing_mode %q: want required or best_effort", cfg.SigningMode)
	}
	switch cfg.SigningFormat {
	case "ssh", "openpgp":
	default:
		return nil, fmt.Errorf("signing_format %q: want ssh or openpgp", cfg.SigningFormat)
	}
	if cfg.SigningKeys == "" {
		log.InfoContext(ctx, "signing_keys is not set: API writes' commits are unsigned")
		return nil, nil
	}
	s, err := keys.ParseSigner(cfg.SigningKeys, cfg.SigningTokenFile)
	if err != nil {
		return nil, fmt.Errorf("signing_keys: %w", err)
	}
	return s, nil
}
