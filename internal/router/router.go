package router

import (
	"context"
	"crypto/rand"
	"fmt"
	"log/slog"
	"net/netip"
	"runtime/debug"
	"sync"
	"time"

	"github.com/jonboulle/clockwork"
	"github.com/prometheus/client_golang/prometheus"
	"go.opentelemetry.io/otel"

	"github.com/hyperspike/gitdb/internal/auth"
	"github.com/hyperspike/gitdb/internal/failpoint"
	"github.com/hyperspike/gitdb/internal/tee"
	"github.com/hyperspike/gitdb/internal/transport"
)

// tracer starts the router's spans. With no OTLP endpoint the global provider is a no-op.
var tracer = otel.Tracer("github.com/hyperspike/gitdb/internal/router")

// Nodes gives the router a client per node; *transport.Registry satisfies it.
type Nodes interface {
	Get(id transport.NodeID) (transport.NodeClient, error)
}

// Config configures a Router. Durations and sizes come from config.Router.
type Config struct {
	ID    string // this router's instance name, recorded in txns.router_id
	Store Store
	Nodes Nodes
	Tee   *tee.Tee
	Auth  *auth.Authenticator
	Authz *auth.Authorizer
	// Provider, when set, decides authorization instead of Authz and ref rules (M5.A1).
	Provider AuthzProvider
	// TrustedProxies are the addresses whose X-Forwarded-For git over HTTPS believes.
	TrustedProxies []netip.Prefix
	Clock          clockwork.Clock
	Log            *slog.Logger
	// AccessLog receives one record per read exchange (M4.O3); nil logs none.
	AccessLog *slog.Logger
	// Registerer receives the router's metrics; nil skips them.
	Registerer prometheus.Registerer

	WriteQuorum      int
	ApplyTimeout     time.Duration
	ControlTimeout   time.Duration
	ReadWait         time.Duration
	HeartbeatTTL     time.Duration
	LocalitySlack    int
	MaxPackInputSize int64
	// HookTimeout bounds one RunHooks call (hook_timeout); 0 means no bound.
	HookTimeout time.Duration
	// BreakerFailures consecutive failures open a node's breaker for BreakerCooldown
	// (design §7.1); 0 disables breakers.
	BreakerFailures int
	BreakerCooldown time.Duration
	// GitAccess turns git access records on (M5.E2): every upload-pack exchange and every
	// refusal, written to git_access in batches by RunGitAccess.
	GitAccess bool
	// ChallengeHold is git_access_challenge_hold: how long an anonymous HTTP request answered
	// with a challenge waits for git's retry with credentials before it is recorded as a
	// probe; 0 means 30s.
	ChallengeHold time.Duration
	// ReadOnly says whether gitdb is read-only (migration 0046) and why; nil is never. Writes
	// are refused early with it; the ref CAS reads the row itself.
	ReadOnly func(ctx context.Context) (string, bool)
	// EventPoll is how often a caught-up event stream looks for rows no NOTIFY announced
	// (M5.E1); 0 means 1s. Real time: it waits on PostgreSQL, not on a GitDB timeout.
	EventPoll time.Duration
}

// Router is the git front end: it serves smart HTTP, runs the write path (design §5) and
// routes reads (design §6).
type Router struct {
	cfg Config
	m   metrics
	br  *breakers

	mu       sync.Mutex
	inflight map[transport.NodeID]int

	apiOnce sync.Once
	api     apiMetrics

	refLog      *wake
	gitAccess   *wake
	access      *gitAccessWriter // nil when git access records are off
	challenges  *challenges      // nil when git access records are off
	endStreams  sync.Once
	streamsDone chan struct{}
}

type metrics struct {
	freshness prometheus.Counter
	pushes    *prometheus.CounterVec
	phase     *prometheus.HistogramVec
	reads     *prometheus.CounterVec
	readTime  *prometheus.HistogramVec
	retries   prometheus.Counter
}

// New returns a Router.
func New(cfg Config) *Router {
	if cfg.WriteQuorum <= 0 {
		cfg.WriteQuorum = 2
	}
	r := &Router{cfg: cfg, inflight: map[transport.NodeID]int{}, refLog: newWake(), gitAccess: newWake(), streamsDone: make(chan struct{})}
	if cfg.Clock == nil {
		r.cfg.Clock = clockwork.NewRealClock()
	}
	if cfg.GitAccess {
		r.access = newGitAccessWriter(cfg.Store.RecordGitAccess, r.cfg.Log, gitAccessQueue)
		r.challenges = newChallenges(cfg.ChallengeHold, challengeKeys, r.record)
	}
	r.br = newBreakers(cfg.BreakerFailures, cfg.BreakerCooldown, r.cfg.Clock)
	r.cfg.Nodes = breakerNodes{inner: cfg.Nodes, b: r.br}
	r.m = metrics{
		freshness: prometheus.NewCounter(prometheus.CounterOpts{Name: "gitdb_read_freshness_violations_total",
			Help: "Reads served by a replica behind repos.generation after read_wait (design §6)."}),
		pushes: prometheus.NewCounterVec(prometheus.CounterOpts{Name: "gitdb_pushes_total",
			Help: "Pushes by outcome."}, []string{"outcome"}),
		phase: prometheus.NewHistogramVec(prometheus.HistogramOpts{Name: "gitdb_push_phase_seconds",
			Help:    "Time spent in each write-path phase (design §5.1).",
			Buckets: prometheus.ExponentialBuckets(0.001, 2, 18)}, []string{"phase"}),
		reads: prometheus.NewCounterVec(prometheus.CounterOpts{Name: "gitdb_reads_total",
			Help: "upload-pack exchanges by kind (advertise, fetch) and outcome (ok, unavailable, error)."}, []string{"kind", "outcome"}),
		readTime: prometheus.NewHistogramVec(prometheus.HistogramOpts{Name: "gitdb_read_seconds",
			Help:    "upload-pack exchange duration, replica choice included (design §6).",
			Buckets: prometheus.ExponentialBuckets(0.001, 2, 18)}, []string{"kind"}),
		retries: prometheus.NewCounter(prometheus.CounterOpts{Name: "gitdb_read_replica_retries_total",
			Help: "Reads moved to another replica because the first could not be opened (M2.L2)."}),
	}
	if cfg.Registerer != nil {
		cfg.Registerer.MustRegister(r.m.freshness, r.m.pushes, r.m.phase, r.m.reads, r.m.readTime, r.m.retries, r.br.transitions, r.br.open)
		if r.access != nil {
			cfg.Registerer.MustRegister(r.access.dropped, r.access.written)
		}
		if t := cfg.Tee; t != nil {
			cfg.Registerer.MustRegister(
				prometheus.NewGaugeFunc(prometheus.GaugeOpts{Name: "gitdb_tee_buffer_bytes_in_use",
					Help: "Bytes of tee_buffer_budget held by pushes in flight (design §5.2)."},
					func() float64 { return float64(t.Budget().InUse()) }),
				prometheus.NewGaugeFunc(prometheus.GaugeOpts{Name: "gitdb_tee_chunks_outstanding",
					Help: "Tee chunks taken from the pool and not yet returned."},
					func() float64 { return float64(t.Pool().Outstanding()) }),
				prometheus.NewCounterFunc(prometheus.CounterOpts{Name: "gitdb_tee_admissions_total",
					Help: "Pushes given their first chunk of tee budget (design §5.1 step 3)."},
					func() float64 { a, _, _ := t.Budget().Admissions(); return float64(a) }),
				prometheus.NewCounterFunc(prometheus.CounterOpts{Name: "gitdb_tee_admission_rejections_total",
					Help: "Pushes refused after waiting admission_wait for budget: the admission-error alert."},
					func() float64 { _, r, _ := t.Budget().Admissions(); return float64(r) }),
				prometheus.NewCounterFunc(prometheus.CounterOpts{Name: "gitdb_tee_admission_wait_seconds_total",
					Help: "Time admitted pushes waited for their first chunk; over gitdb_tee_admissions_total, the mean admission wait."},
					func() float64 { _, _, w := t.Budget().Admissions(); return w.Seconds() }))
		}
	}
	return r
}

// Agent is the agent= capability value.
var Agent = func() string {
	if bi, ok := debug.ReadBuildInfo(); ok && bi.Main.Version != "" && bi.Main.Version != "(devel)" {
		return "gitdb/" + bi.Main.Version
	}
	return "gitdb/dev"
}()

// scoped tags ctx with this router's instance, so a failpoint can target one router.
func (r *Router) scoped(ctx context.Context) context.Context {
	return failpoint.WithScope(ctx, r.cfg.ID)
}

func newTxID() (transport.TxID, error) {
	var t transport.TxID
	_, err := rand.Read(t[:])
	// RFC 4122 version 4 bits, so the id is a well-formed uuid in txns.id.
	t[6] = t[6]&0x0f | 0x40
	t[8] = t[8]&0x3f | 0x80
	return t, err
}

func (r *Router) observe(phase string, since time.Time) {
	r.m.phase.WithLabelValues(phase).Observe(r.cfg.Clock.Since(since).Seconds())
}

func mib(n int64) string { return fmt.Sprintf("%.1f MiB", float64(n)/(1<<20)) }
