package router

import (
	"context"
	"crypto/rand"
	"fmt"
	"log/slog"
	"runtime/debug"
	"sync"
	"time"

	"github.com/jonboulle/clockwork"
	"github.com/prometheus/client_golang/prometheus"

	"github.com/hyperspike/gitdb/internal/auth"
	"github.com/hyperspike/gitdb/internal/failpoint"
	"github.com/hyperspike/gitdb/internal/tee"
	"github.com/hyperspike/gitdb/internal/transport"
)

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
	Clock clockwork.Clock
	Log   *slog.Logger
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
}

// Router is the git front end: it serves smart HTTP, runs the write path (design §5) and
// routes reads (design §6).
type Router struct {
	cfg Config
	m   metrics
	br  *breakers

	mu       sync.Mutex
	inflight map[transport.NodeID]int
}

type metrics struct {
	freshness prometheus.Counter
	pushes    *prometheus.CounterVec
	phase     *prometheus.HistogramVec
}

// New returns a Router.
func New(cfg Config) *Router {
	if cfg.WriteQuorum <= 0 {
		cfg.WriteQuorum = 2
	}
	r := &Router{cfg: cfg, inflight: map[transport.NodeID]int{}}
	if cfg.Clock == nil {
		r.cfg.Clock = clockwork.NewRealClock()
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
	}
	if cfg.Registerer != nil {
		cfg.Registerer.MustRegister(r.m.freshness, r.m.pushes, r.m.phase, r.br.transitions, r.br.open)
		if t := cfg.Tee; t != nil {
			cfg.Registerer.MustRegister(
				prometheus.NewGaugeFunc(prometheus.GaugeOpts{Name: "gitdb_tee_buffer_bytes_in_use",
					Help: "Bytes of tee_buffer_budget held by pushes in flight (design §5.2)."},
					func() float64 { return float64(t.Budget().InUse()) }),
				prometheus.NewGaugeFunc(prometheus.GaugeOpts{Name: "gitdb_tee_chunks_outstanding",
					Help: "Tee chunks taken from the pool and not yet returned."},
					func() float64 { return float64(t.Pool().Outstanding()) }))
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
