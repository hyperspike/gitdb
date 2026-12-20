package testcluster

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jonboulle/clockwork"
	"go.opentelemetry.io/contrib/instrumentation/google.golang.org/grpc/otelgrpc"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"

	"github.com/hyperspike/gitdb/internal/app"
	"github.com/hyperspike/gitdb/internal/certs"
	"github.com/hyperspike/gitdb/internal/config"
	"github.com/hyperspike/gitdb/internal/failpoint"
	"github.com/hyperspike/gitdb/internal/gitexec"
	"github.com/hyperspike/gitdb/internal/invariant"
	"github.com/hyperspike/gitdb/internal/keys"
	"github.com/hyperspike/gitdb/internal/node"
	"github.com/hyperspike/gitdb/internal/objstore"
	"github.com/hyperspike/gitdb/internal/store/pgtest"
	"github.com/hyperspike/gitdb/internal/telemetry"
	"github.com/hyperspike/gitdb/internal/transport"
	"github.com/hyperspike/gitdb/internal/transport/faulty"
	tgrpc "github.com/hyperspike/gitdb/internal/transport/grpc"
)

var server *pgtest.Server

// Main runs a test package's tests with one PostgreSQL container shared by every cluster in
// the package. Call it from TestMain: `os.Exit(testcluster.Main(m))`.
func Main(m *testing.M) int { return pgtest.RunMain(m, &server) }

// Options shape a cluster.
type Options struct {
	Nodes      int
	Routers    int
	Reconciler bool
	// StubNodes runs node.Stub instead of the real node, for tests of the plumbing alone.
	StubNodes bool
	// Env holds extra GITDB_* settings applied to every service, e.g. "GITDB_ADMISSION_WAIT=50ms".
	Env []string
	// Backups gives nodes an object store (versitygw, one bucket per test) and the
	// reconciler a file KEK store, which turns its backup loops on (M4.B1).
	Backups bool
	// ObjectLock (with Backups) sets the bucket up as production's: object lock for a day,
	// and nodes holding write-only credentials (M4.B4, F23).
	ObjectLock bool
	// Postgres is the server to clone the cluster's database on; nil uses the package's,
	// which Main starts.
	Postgres *pgtest.Server
	// RealTime keeps the fake clock at the wall clock, advancing it every 50ms, for callers
	// that mint time-bound credentials with the real time and never move the clock themselves.
	RealTime bool
}

// Cluster is GitDB running in-process: real PostgreSQL (a fresh database), real gRPC on
// loopback, and every service built by internal/app with a fake clock and a faulty transport.
// Failpoints and the crash hook are process-wide, so tests that use them must not run in
// parallel.
type Cluster struct {
	t      testing.TB
	opts   Options
	DB     *pgtest.DB
	clock  *clockwork.FakeClock
	faults *faulty.Faults
	logs   *syncBuffer
	access *syncBuffer // every router's read access log (M4.O3)
	// skipCheck turns off the invariant check at cleanup, for tests of documented losses.
	skipCheck atomic.Bool

	mu          sync.Mutex
	nodes       map[transport.NodeID]*nodeProc
	order       []transport.NodeID
	routers     []*proc
	registries  []*transport.Registry
	gitURLs     []string
	metricsURLs []string
	reconcilers []*proc
	recMetrics  []string
	nodeMetrics map[transport.NodeID]string
	rings       []*keys.Ring
	// routerCrashes counts crash failpoints fired in each router (by instance name).
	routerCrashes map[string]int
	kekFile       string
	kekDir        string
	backupEnv     []string // the nodes'
	reconcilerS3  []string
	objects       *objstore.S3
	nodeObjects   *objstore.S3
	s3proxy       *tcpProxy
	hostKeyFile   string
	sshAddrs      []string
	apiAddrs      []string // each router's public git API (M5.R1), plaintext
	pki           *pki
}

type proc struct {
	cancel context.CancelCauseFunc
	done   chan error
}

type nodeProc struct {
	proc
	id         transport.NodeID
	ctlAddr    string
	bulkAddr   string
	readAddr   string
	dataDir    string
	login      string
	stub       *node.Stub
	running    bool
	stopping   bool // a stop is under way; running stays true until it finishes
	crashCount int
}

// New starts a cluster. Everything is stopped, and the invariant checker run, when the test
// ends.
func New(t testing.TB, o Options) *Cluster {
	t.Helper()
	pg := o.Postgres
	if pg == nil {
		pg = server
	}
	if pg == nil {
		t.Fatal("testcluster: call testcluster.Main from TestMain, or set Options.Postgres")
	}
	c := &Cluster{
		t: t, opts: o, DB: pg.NewDB(t), clock: clockwork.NewFakeClockAt(time.Now()), faults: faulty.New(),
		logs: &syncBuffer{}, access: &syncBuffer{}, nodes: map[transport.NodeID]*nodeProc{},
	}
	c.pki = newPKI(t)
	c.kekFile = filepath.Join(t.TempDir(), "platform.kek")
	if err := keys.GenerateFileKEK(c.kekFile); err != nil {
		t.Fatal(err)
	}
	c.hostKeyFile = filepath.Join(t.TempDir(), "ssh_host_ed25519_key")
	writeSSHKey(t, c.hostKeyFile)
	if o.Backups {
		c.setupBackups()
	}
	c.recordHistory()
	failpoint.Reset()
	failpoint.SetCrashHook(func(scope, _ string) { go c.crash(transport.NodeID(scope)) })
	t.Cleanup(func() {
		c.stopAll()
		failpoint.Reset()
		failpoint.SetCrashHook(func(string, string) { os.Exit(137) })
		if t.Failed() {
			t.Logf("cluster logs:\n%s", c.logs.String())
		}
	})

	if o.RealTime {
		stop := make(chan struct{})
		done := make(chan struct{})
		go func() {
			defer close(done)
			tick := time.NewTicker(50 * time.Millisecond)
			defer tick.Stop()
			for {
				select {
				case <-stop:
					return
				case <-tick.C:
					if d := time.Until(c.clock.Now()); d < 0 {
						c.clock.Advance(-d)
					}
				}
			}
		}()
		t.Cleanup(func() { close(stop); <-done })
	}
	for i := 1; i <= o.Nodes; i++ {
		c.startNode(transport.NodeID(fmt.Sprintf("n%d", i)), true)
	}
	for range o.Routers {
		c.startRouter()
	}
	if o.Reconciler {
		c.StartReconciler()
	}
	t.Cleanup(func() { // runs first: cleanups are LIFO
		if !c.skipCheck.Load() {
			c.Check(t)
		}
	})
	return c
}

// SkipFinalCheck turns off the invariant check at cleanup, for a test whose point is a loss
// the design documents (F14); the test checks the report itself.
func (c *Cluster) SkipFinalCheck() { c.skipCheck.Store(true) }

// Clock is the fake clock every service uses.
func (c *Cluster) Clock() *clockwork.FakeClock { return c.clock }

// Faults is the rule set applied to every router's node clients.
func (c *Cluster) Faults() *faulty.Faults { return c.faults }

// Partition drops every call from the routers to node; Heal restores them.
func (c *Cluster) Partition(id transport.NodeID) { c.faults.Partition(id) }

// Heal undoes Partition.
func (c *Cluster) Heal(id transport.NodeID) { c.faults.Heal(id) }

// Failpoints sets a failpoint rule for the rest of the test. Rules are cleared when the
// cluster stops. Without -tags failpoints it fails the test.
func (c *Cluster) Failpoints(r failpoint.Rule) {
	c.t.Helper()
	if err := failpoint.Set(r); err != nil {
		c.t.Fatal(err)
	}
}

// Nodes returns the node ids in start order.
func (c *Cluster) Nodes() []transport.NodeID {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]transport.NodeID(nil), c.order...)
}

// Stub returns a node's recording stub (Options.StubNodes only).
func (c *Cluster) Stub(id transport.NodeID) *node.Stub {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.nodes[id].stub
}

// Running reports whether a node is up.
func (c *Cluster) Running(id transport.NodeID) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.nodes[id].running
}

// RouterCrashes is how many crash failpoints router instance r ("r1", ...) has hit.
func (c *Cluster) RouterCrashes(r string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.routerCrashes[r]
}

// Crashes returns how many times a node was stopped by a crash failpoint.
func (c *Cluster) Crashes(id transport.NodeID) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.nodes[id].crashCount
}

// Client returns router r's client for a node, with the cluster's faults applied.
func (c *Cluster) Client(r int, id transport.NodeID) transport.NodeClient {
	c.t.Helper()
	c.mu.Lock()
	reg := c.registries[r]
	c.mu.Unlock()
	cl, err := reg.Get(id)
	if err != nil {
		c.t.Fatal(err)
	}
	return cl
}

func (c *Cluster) logger(service, instance string) *slog.Logger {
	return telemetry.NewLogger(telemetry.LogOptions{Service: service, Instance: instance, Format: "text", Level: "debug", Out: c.logs})
}

func listen(t testing.TB, addr string) net.Listener {
	t.Helper()
	l, err := net.Listen("tcp", addr)
	if err != nil {
		t.Fatalf("testcluster: listen %s: %v", addr, err)
	}
	return l
}

func (c *Cluster) loadConfig(cfg any, env ...string) {
	c.t.Helper()
	// Heartbeats tick on the fake clock, but their ages are measured by PostgreSQL in real
	// time, so a test that ran longer than heartbeat_ttl would see every node as stale. Tests
	// of liveness set GITDB_HEARTBEAT_TTL themselves and advance the clock.
	env = append(env, "GITDB_TELEMETRY_PPROF_ADDR=", "GITDB_LOG_FORMAT=text", "GITDB_HEARTBEAT_TTL=1h", "GITDB_DRAIN_DELAY=1ms")
	env = append(env, c.opts.Env...)
	if err := config.Load("testcluster", cfg, config.Options{Environ: env}); err != nil {
		c.t.Fatalf("testcluster: config: %v", err)
	}
}

// start runs a service in the background and waits until it is ready.
func (c *Cluster) start(run func(ctx context.Context, ready func()) error) *proc {
	c.t.Helper()
	p, err := c.tryStart(run)
	if err != nil {
		c.t.Fatalf("testcluster: %v", err)
	}
	return p
}

func (c *Cluster) tryStart(run func(ctx context.Context, ready func()) error) (*proc, error) {
	ctx, cancel := context.WithCancelCause(context.Background())
	p := &proc{cancel: cancel, done: make(chan error, 1)}
	ready := make(chan struct{})
	var once sync.Once
	go func() { p.done <- run(ctx, func() { once.Do(func() { close(ready) }) }) }()
	select {
	case <-ready:
	case err := <-p.done:
		cancel(nil)
		return nil, fmt.Errorf("service failed to start: %w", err)
	case <-time.After(30 * time.Second):
		cancel(nil)
		return nil, errors.New("service not ready after 30s")
	}
	return p, nil
}

func (c *Cluster) startNode(id transport.NodeID, first bool) {
	c.t.Helper()
	if err := c.tryStartNode(id, first); err != nil {
		c.t.Fatalf("testcluster: %v", err)
	}
}

func (c *Cluster) tryStartNode(id transport.NodeID, first bool) error {
	c.mu.Lock()
	n := c.nodes[id]
	c.mu.Unlock()
	if first {
		n = &nodeProc{id: id, dataDir: c.t.TempDir()}
		if c.opts.StubNodes {
			n.stub = node.NewStub(id)
		}
		n.login = c.DB.CreateNodeLogin(c.t, string(id))
	}
	// A restarted node listens on the same addresses, so routers reconnect to it.
	ctl, bulk, read := listen(c.t, orAny(n.ctlAddr)), listen(c.t, orAny(n.bulkAddr)), listen(c.t, orAny(n.readAddr))
	n.ctlAddr, n.bulkAddr, n.readAddr = ctl.Addr().String(), bulk.Addr().String(), read.Addr().String()

	var cfg config.Node
	nodeID := certs.Identity{Role: certs.RoleNode, Name: string(id)}
	c.loadConfig(&cfg, append(append([]string{"GITDB_PG_DSN=" + c.DB.DSN(n.login), "GITDB_NODE_ID=" + string(id), "GITDB_DATA_DIR=" + n.dataDir,
		"GITDB_INSTANCE=" + string(id), "GITDB_SECRET_FINDING_KEY_FILE=" + c.kekFile}, c.backupEnv...), c.pki.env(nodeID)...)...)
	var handler transport.NodeServer // nil runs the real node
	if n.stub != nil {
		handler = n.stub
	}
	nodeHTTP := listen(c.t, "127.0.0.1:0")
	c.mu.Lock()
	if c.nodeMetrics == nil {
		c.nodeMetrics = map[transport.NodeID]string{}
	}
	c.nodeMetrics[id] = "http://" + nodeHTTP.Addr().String() + "/metrics"
	c.mu.Unlock()
	p, err := c.tryStart(func(ctx context.Context, ready func()) error {
		return app.RunNode(ctx, cfg, app.NodeDeps{
			Deps:    app.Deps{Clock: c.clock, Log: c.logger("gitdb-node", string(id)), HTTP: nodeHTTP, Ready: ready},
			Handler: handler, Control: ctl, Bulk: bulk, Read: read,
			Dialer: c.faults.Dialer(tgrpc.Dialer(c.pki.client(nodeID, tgrpc.ClientOptions{ControlTimeout: cfg.ControlRPCTimeout.D(), ReconnectMax: cfg.ReconnectMax.D()}))),
		})
	})
	if err != nil {
		return err
	}
	c.mu.Lock()
	n.proc, n.running = *p, true
	if first {
		c.nodes[id] = n
		c.order = append(c.order, id)
	}
	c.mu.Unlock()
	return nil
}

func orAny(addr string) string {
	if addr == "" {
		return "127.0.0.1:0"
	}
	return addr
}

func (c *Cluster) startRouter() {
	c.t.Helper()
	i := len(c.routers)
	var cfg config.Router
	routerID := certs.Identity{Role: certs.RoleRouter, Name: fmt.Sprintf("r%d", i+1)}
	c.loadConfig(&cfg, append([]string{"GITDB_PG_DSN=" + c.DB.DSN("gitdb_router"), fmt.Sprintf("GITDB_INSTANCE=r%d", i+1),
		"GITDB_PLATFORM_KEK_FILE=" + c.kekFile, "GITDB_SSH_HOST_KEY_FILES=" + c.hostKeyFile}, c.pki.env(routerID)...)...)
	// The otelgrpc client handler carries trace context to the nodes, as RouterDialer's
	// telemetry options do in production.
	dialer := c.faults.Dialer(tgrpc.Dialer(c.pki.client(routerID, tgrpc.ClientOptions{ControlTimeout: cfg.ControlRPCTimeout.D(), ReconnectMax: cfg.ReconnectMax.D(),
		DialOptions: []grpc.DialOption{grpc.WithStatsHandler(otelgrpc.NewClientHandler())}})))
	var reg *transport.Registry
	var ring *keys.Ring
	gitLis, httpLis, sshLis, apiLis := listen(c.t, "127.0.0.1:0"), listen(c.t, "127.0.0.1:0"), listen(c.t, "127.0.0.1:0"), listen(c.t, "127.0.0.1:0")
	p := c.start(func(ctx context.Context, ready func()) error {
		return app.RunRouter(ctx, cfg, app.RouterDeps{
			Deps:       app.Deps{Clock: c.clock, Log: c.logger("gitdb-router", fmt.Sprintf("r%d", i+1)), HTTP: httpLis, Ready: ready},
			Dialer:     dialer,
			OnRegistry: func(r *transport.Registry) { reg = r },
			OnRing:     func(r *keys.Ring) { ring = r },
			AccessLog:  c.access,
			Git:        gitLis,
			SSH:        sshLis,
			API:        apiLis,
		})
	})
	c.mu.Lock()
	c.routers = append(c.routers, p)
	c.registries = append(c.registries, reg)
	c.rings = append(c.rings, ring)
	c.gitURLs = append(c.gitURLs, "http://"+gitLis.Addr().String())
	c.sshAddrs = append(c.sshAddrs, sshLis.Addr().String())
	c.apiAddrs = append(c.apiAddrs, apiLis.Addr().String())
	c.metricsURLs = append(c.metricsURLs, "http://"+httpLis.Addr().String()+"/metrics")
	c.mu.Unlock()
}

// StartReconciler starts another reconciler (rc1, rc2, ...) and returns its index. Only one
// at a time holds the advisory lock and runs the loops (M2.C1).
func (c *Cluster) StartReconciler() int {
	c.t.Helper()
	c.mu.Lock()
	i := len(c.reconcilers)
	c.mu.Unlock()
	name := fmt.Sprintf("rc%d", i+1)
	var cfg config.Reconciler
	recID := certs.Identity{Role: certs.RoleReconciler, Name: name}
	env := append([]string{"GITDB_PG_DSN=" + c.DB.DSN("gitdb_reconciler"), "GITDB_INSTANCE=" + name, "GITDB_PLATFORM_KEK_FILE=" + c.kekFile}, c.pki.env(recID)...)
	if c.kekDir != "" {
		env = append(append(env, c.reconcilerS3...), "GITDB_KEK_STORE=file:"+c.kekDir)
	}
	c.loadConfig(&cfg, env...)
	httpLis := listen(c.t, "127.0.0.1:0")
	p := c.start(func(ctx context.Context, ready func()) error {
		return app.RunReconciler(ctx, cfg, app.ReconcilerDeps{
			Deps:   app.Deps{Clock: c.clock, Log: c.logger("gitdb-reconciler", name), HTTP: httpLis, Ready: ready},
			Dialer: c.faults.Dialer(tgrpc.Dialer(c.pki.client(recID, tgrpc.ClientOptions{ControlTimeout: cfg.ControlRPCTimeout.D(), ReconnectMax: cfg.ReconnectMax.D()}))),
		})
	})
	c.mu.Lock()
	c.reconcilers = append(c.reconcilers, p)
	c.recMetrics = append(c.recMetrics, "http://"+httpLis.Addr().String()+"/metrics")
	c.mu.Unlock()
	return i
}

// KillReconciler stops reconciler i. Its database session ends, which releases the advisory
// lock as a crash would (F16).
func (c *Cluster) KillReconciler(i int) {
	c.t.Helper()
	c.mu.Lock()
	p := c.reconcilers[i]
	c.reconcilers[i] = nil
	c.mu.Unlock()
	if p == nil {
		return
	}
	p.cancel(errors.New("killed"))
	select {
	case err := <-p.done:
		if err != nil {
			c.t.Logf("testcluster: killed reconciler %d returned %v", i, err)
		}
	case <-time.After(30 * time.Second):
		c.t.Fatalf("testcluster: reconciler %d did not stop", i)
	}
}

// ReconcilerMetric reads a metric from reconciler i.
func (c *Cluster) ReconcilerMetric(i int, name string) float64 {
	c.t.Helper()
	c.mu.Lock()
	u := c.recMetrics[i]
	c.mu.Unlock()
	return c.scrape(u, name)
}

// Kill stops a node at once, as a crash would; its data directory is kept.
func (c *Cluster) Kill(id transport.NodeID) {
	c.t.Helper()
	if err := c.stopNode(id); err != nil {
		c.t.Fatalf("testcluster: kill %s: %v", id, err)
	}
}

func (c *Cluster) stopNode(id transport.NodeID) error {
	c.mu.Lock()
	n, ok := c.nodes[id]
	if !ok || !n.running || n.stopping {
		c.mu.Unlock()
		return nil
	}
	n.stopping = true
	p := n.proc // Restart replaces n.proc, so work on a copy
	c.mu.Unlock()
	p.cancel(app.ErrKilled)
	var err error
	select {
	case err = <-p.done:
	case <-time.After(30 * time.Second):
		err = errors.New("did not stop within 30s")
	}
	c.mu.Lock()
	n.running, n.stopping = false, false
	c.mu.Unlock()
	return err
}

// crash is the crash hook: a failpoint fired crash in node id's code.
//
// A router's crash points drop the request with no cleanup and the router itself keeps
// serving: in-process, "the router died mid-push" and "a new router took its place" look the
// same to everything else.
func (c *Cluster) crash(id transport.NodeID) {
	c.mu.Lock()
	n, ok := c.nodes[id]
	if !ok {
		if c.routerCrashes == nil {
			c.routerCrashes = map[string]int{}
		}
		c.routerCrashes[string(id)]++
		c.mu.Unlock()
		return
	}
	n.crashCount++
	c.mu.Unlock()
	if err := c.stopNode(id); err != nil {
		c.t.Errorf("testcluster: crash %s: %v", id, err)
	}
}

// Restart starts a stopped node again with its data directory and addresses.
func (c *Cluster) Restart(id transport.NodeID) {
	c.t.Helper()
	if c.Running(id) {
		c.t.Fatalf("testcluster: restart %s: still running", id)
	}
	c.startNode(id, false)
}

// TryRestart is Restart that returns the node's startup error instead of failing the test.
func (c *Cluster) TryRestart(id transport.NodeID) error {
	c.t.Helper()
	if c.Running(id) {
		return fmt.Errorf("testcluster: restart %s: still running", id)
	}
	return c.tryStartNode(id, false)
}

func (c *Cluster) stopAll() {
	stop := func(p *proc) {
		if p == nil {
			return
		}
		p.cancel(nil)
		select {
		case err := <-p.done:
			if err != nil {
				c.t.Errorf("testcluster: service stopped with %v", err)
			}
		case <-time.After(30 * time.Second):
			c.t.Errorf("testcluster: service did not stop within 30s")
		}
	}
	for _, r := range c.reconcilers {
		stop(r)
	}
	for _, r := range c.routers {
		stop(r)
	}
	for _, id := range c.Nodes() {
		if err := c.stopNode(id); err != nil {
			c.t.Errorf("testcluster: stop %s: %v", id, err)
		}
	}
}

// recordHistory installs a trigger that records every change of a replica's
// applied_generation, whoever makes it, for the I4 check.
func (c *Cluster) recordHistory() {
	c.t.Helper()
	_, err := c.DB.Super.Exec(context.Background(), `
		CREATE SCHEMA gitdb_test;
		CREATE TABLE gitdb_test.replica_history (
		  repo_id bigint, node_id text, from_gen bigint, to_gen bigint,
		  at timestamptz NOT NULL DEFAULT clock_timestamp());
		CREATE FUNCTION gitdb_test.record_apply() RETURNS trigger
		LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog AS $$
		BEGIN
		  INSERT INTO gitdb_test.replica_history (repo_id, node_id, from_gen, to_gen)
		  VALUES (NEW.repo_id, NEW.node_id, OLD.applied_generation, NEW.applied_generation);
		  RETURN NULL;
		END $$;
		CREATE TRIGGER record_apply AFTER UPDATE OF applied_generation ON public.replicas
		  FOR EACH ROW WHEN (OLD.applied_generation IS DISTINCT FROM NEW.applied_generation)
		  EXECUTE FUNCTION gitdb_test.record_apply();`)
	if err != nil {
		c.t.Fatalf("testcluster: install history trigger: %v", err)
	}
}

func (c *Cluster) history(ctx context.Context) ([]invariant.Transition, error) {
	rows, err := c.DB.Super.Query(ctx, `SELECT repo_id, node_id, from_gen, to_gen, at FROM gitdb_test.replica_history ORDER BY at`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []invariant.Transition
	for rows.Next() {
		var t invariant.Transition
		if err := rows.Scan(&t.Repo, &t.Node, &t.From, &t.To, &t.At); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// Check runs the invariant checker and fails the test on any violation. New registers it to
// run when the test ends, so every test ends with a check.
func (c *Cluster) Check(t testing.TB) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	r, err := c.CheckReport(ctx, !c.opts.StubNodes)
	if err != nil {
		t.Errorf("invariant checker: %v", err)
		return
	}
	if !r.OK() {
		t.Errorf("invariants violated: %s", r)
	}
}

// CheckReport runs the invariant checker and returns its report. full adds I1 and I2, which
// read every replica's repo and need the cluster quiet; without it only PostgreSQL is checked
// (the soak's fast check, M2.F3).
func (c *Cluster) CheckReport(ctx context.Context, full bool) (invariant.Report, error) {
	var cfg config.Reconciler
	c.loadConfig(&cfg, "GITDB_PG_DSN=unused")
	// Quorum is the cluster's write_quorum: 1 in the single-node profile (M5.S1).
	env := invariant.Env{DB: c.DB.Super, TxnTTL: cfg.TxnTTL.D(), History: c.history, Quorum: cfg.WriteQuorum}
	if full {
		git, err := gitexec.New(ctx, gitexec.Options{Home: c.t.TempDir()})
		if err != nil {
			return invariant.Report{}, err
		}
		env.Nodes = localNodes{c: c, git: git}
	}
	return invariant.Run(ctx, env)
}

// syncBuffer collects every service's logs, printed if the test fails.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// AccessLog returns every router's read access log so far, one JSON record per line.
func (c *Cluster) AccessLog() string { return c.access.String() }

// GitURL returns router r's git endpoint, e.g. http://127.0.0.1:41234.
func (c *Cluster) GitURL(r int) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.gitURLs[r]
}

// APIAddr is router r's public API address.
func (c *Cluster) APIAddr(r int) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.apiAddrs[r]
}

// APIConn dials router r's public git API (M5.R1). The cluster serves it without TLS.
func (c *Cluster) APIConn(r int) *grpc.ClientConn {
	c.t.Helper()
	c.mu.Lock()
	addr := c.apiAddrs[r]
	c.mu.Unlock()
	conn, err := grpc.NewClient(addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		c.t.Fatal(err)
	}
	c.t.Cleanup(func() { _ = conn.Close() })
	return conn
}

// RefreshRegistries makes every router re-read the nodes table now.
func (c *Cluster) RefreshRegistries() {
	c.t.Helper()
	c.mu.Lock()
	regs := append([]*transport.Registry(nil), c.registries...)
	c.mu.Unlock()
	for _, r := range regs {
		if err := r.Refresh(context.Background()); err != nil {
			c.t.Fatal(err)
		}
	}
}

// Metric returns the value of an unlabelled metric from router r's /metrics.
func (c *Cluster) Metric(r int, name string) float64 {
	c.t.Helper()
	c.mu.Lock()
	u := c.metricsURLs[r]
	c.mu.Unlock()
	return c.scrape(u, name)
}

func (c *Cluster) scrape(u, name string) float64 {
	c.t.Helper()
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, u, nil)
	if err != nil {
		c.t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		c.t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		c.t.Fatal(err)
	}
	for line := range strings.SplitSeq(string(b), "\n") {
		if v, ok := strings.CutPrefix(line, name+" "); ok {
			f, err := strconv.ParseFloat(v, 64)
			if err != nil {
				c.t.Fatal(err)
			}
			return f
		}
	}
	c.t.Fatalf("metric %s not found", name)
	return 0
}

// DataDir returns a node's data directory.
func (c *Cluster) DataDir(id transport.NodeID) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.nodes[id].dataDir
}

// localNodes is invariant.Nodes over the nodes' data directories, read with git directly.
type localNodes struct {
	c   *Cluster
	git *gitexec.Runner
}

func (l localNodes) dir(id string, repo int64) (string, error) {
	l.c.mu.Lock()
	n, ok := l.c.nodes[transport.NodeID(id)]
	l.c.mu.Unlock()
	if !ok {
		return "", fmt.Errorf("%w: no node %s", invariant.ErrUnavailable, id)
	}
	return node.RepoPath(n.dataDir, transport.RepoID(repo)), nil
}

func (l localNodes) Refs(ctx context.Context, nodeID string, repo int64) (map[string]string, error) {
	d, err := l.dir(nodeID, repo)
	if err != nil {
		return nil, err
	}
	if _, err := os.Stat(d); errors.Is(err, os.ErrNotExist) {
		return map[string]string{}, nil // a lost replica has no refs (I2 reports it)
	}
	refs, err := l.git.ForEachRef(ctx, d)
	if err != nil {
		return nil, err
	}
	out := make(map[string]string, len(refs))
	for _, r := range refs {
		out[r.Name] = r.OID
	}
	return out, nil
}

func (l localNodes) Closure(ctx context.Context, nodeID string, repo int64, tips []string) error {
	d, err := l.dir(nodeID, repo)
	if err != nil {
		return err
	}
	if _, err := os.Stat(d); errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("%w: the repo's directory is gone", invariant.ErrMissing)
	}
	err = l.git.Run(ctx, gitexec.Cmd{Dir: d, Stdin: strings.NewReader(strings.Join(tips, "\n") + "\n"),
		Args: []string{"rev-list", "--objects", "--stdin", "--quiet"}})
	var ge *gitexec.Error
	if errors.As(err, &ge) {
		return fmt.Errorf("%w: %s", invariant.ErrMissing, strings.TrimSpace(ge.Stderr))
	}
	return err
}

// Ring is router r's session key ring.
func (c *Cluster) Ring(r int) *keys.Ring {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.rings[r]
}

// MetricsURLs returns every running service's /metrics URL, keyed by service and instance.
func (c *Cluster) MetricsURLs() map[string]string {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := map[string]string{}
	for i, u := range c.metricsURLs {
		out[fmt.Sprintf("router/%d", i)] = u
	}
	for i, u := range c.recMetrics {
		out[fmt.Sprintf("reconciler/%d", i)] = u
	}
	for id, u := range c.nodeMetrics {
		out["node/"+string(id)] = u
	}
	return out
}

// StopRouter stops router i gracefully, as SIGTERM does (it drains: design §10.3), and returns
// a channel that gets its exit once it has stopped.
func (c *Cluster) StopRouter(i int) <-chan error {
	c.mu.Lock()
	p := c.routers[i]
	c.routers[i] = nil
	c.mu.Unlock()
	p.cancel(nil)
	return p.done
}
