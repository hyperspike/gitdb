package invariant

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// Violation is one broken invariant, with enough evidence to start debugging.
type Violation struct {
	Check    string
	Repo     int64
	Node     string // empty when not about one replica
	Evidence string
}

func (v Violation) String() string {
	s := fmt.Sprintf("%s: repo %d", v.Check, v.Repo)
	if v.Node != "" {
		s += " node " + v.Node
	}
	return s + ": " + v.Evidence
}

// Report is the result of a run.
type Report struct {
	Checked    []string
	Violations []Violation
}

// OK reports whether no invariant was violated.
func (r Report) OK() bool { return len(r.Violations) == 0 }

func (r Report) String() string {
	if r.OK() {
		return fmt.Sprintf("ok: %s", strings.Join(r.Checked, ", "))
	}
	lines := make([]string, len(r.Violations))
	for i, v := range r.Violations {
		lines[i] = v.String()
	}
	return fmt.Sprintf("%d violation(s):\n  %s", len(r.Violations), strings.Join(lines, "\n  "))
}

// Querier runs queries; *pgxpool.Pool and *pgx.Conn satisfy it. The checker only reads. In
// production it runs as gitdb_reconciler, whose policies cover the tables it reads.
type Querier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

// Transition is one recorded change of a replica's applied_generation.
type Transition struct {
	Repo     int64
	Node     string
	From, To int64
	At       time.Time
}

// Env is what checks read.
type Env struct {
	DB     Querier
	TxnTTL time.Duration
	// Repo limits the checks to one repo when non-zero.
	Repo int64
	// History returns the recorded applied_generation transitions, for I4. The test cluster
	// records them with a trigger; nil skips the check.
	History func(context.Context) ([]Transition, error)
	// Nodes reads replicas' repos for I1 and I2; nil skips both.
	Nodes Nodes
	// Quorum is write_quorum, for I1; 0 means 2.
	Quorum int
}

// Check is one pluggable check.
type Check struct {
	Name string
	Run  func(context.Context, Env) ([]Violation, error)
}

// Default is every check. I1 and I2 run only when Env.Nodes is set.
var Default = []Check{Generations, StuckTxns, AppliedMonotonic, LocalRefs, ObjectsOnQuorum}

// Run runs checks (Default if none) and collects every violation. An error means a check
// couldn't run, not that an invariant failed.
func Run(ctx context.Context, env Env, checks ...Check) (Report, error) {
	if len(checks) == 0 {
		checks = Default
	}
	var r Report
	for _, c := range checks {
		vs, err := c.Run(ctx, env)
		if err != nil {
			return r, fmt.Errorf("invariant: %s: %w", c.Name, err)
		}
		r.Checked = append(r.Checked, c.Name)
		r.Violations = append(r.Violations, vs...)
	}
	return r, nil
}

// Generations checks that no replica is ahead of PostgreSQL. A replica's applied_generation above
// repos.generation means it claims refs that were never committed (design §3, I2/I4).
var Generations = Check{Name: "generations", Run: func(ctx context.Context, env Env) ([]Violation, error) {
	rows, err := env.DB.Query(ctx, `
		SELECT r.repo_id, r.node_id, r.applied_generation, p.generation
		  FROM replicas r JOIN repos p ON p.id = r.repo_id
		 WHERE (r.applied_generation > p.generation OR r.applied_generation < 0)
		   AND ($1 = 0 OR r.repo_id = $1)
		 ORDER BY r.repo_id, r.node_id`, env.Repo)
	if err != nil {
		return nil, err
	}
	var out []Violation
	for rows.Next() {
		var repo, applied, gen int64
		var node string
		if err := rows.Scan(&repo, &node, &applied, &gen); err != nil {
			return nil, err
		}
		out = append(out, Violation{Check: "generations", Repo: repo, Node: node,
			Evidence: fmt.Sprintf("applied_generation %d, repos.generation %d", applied, gen)})
	}
	return out, rows.Err()
}}

// StuckTxns checks that no transaction stays open longer than txn_ttl; the reconciler's sweep should
// have aborted it (design §7).
var StuckTxns = Check{Name: "stuck-txns", Run: func(ctx context.Context, env Env) ([]Violation, error) {
	ttl := env.TxnTTL
	if ttl <= 0 {
		ttl = time.Hour
	}
	rows, err := env.DB.Query(ctx, `
		SELECT repo_id, id::text, state, extract(epoch FROM now() - started_at)::float8
		  FROM txns
		 WHERE finished_at IS NULL AND started_at < now() - make_interval(secs => $1) - open_for
		   AND ($2 = 0 OR repo_id = $2)
		 ORDER BY started_at`, ttl.Seconds(), env.Repo)
	if err != nil {
		return nil, err
	}
	var out []Violation
	for rows.Next() {
		var repo int64
		var id, state string
		var ageSecs float64
		if err := rows.Scan(&repo, &id, &state, &ageSecs); err != nil {
			return nil, err
		}
		age := time.Duration(ageSecs * float64(time.Second))
		out = append(out, Violation{Check: "stuck-txns", Repo: repo,
			Evidence: fmt.Sprintf("txn %s in state %s for %v (txn_ttl %v)", id, state, age.Round(time.Second), ttl)})
	}
	return out, rows.Err()
}}

// AppliedMonotonic is I4: a replica's applied_generation never goes down.
var AppliedMonotonic = Check{Name: "I4-monotonic-apply", Run: func(ctx context.Context, env Env) ([]Violation, error) {
	if env.History == nil {
		return nil, nil
	}
	hist, err := env.History(ctx)
	if err != nil {
		return nil, err
	}
	var out []Violation
	for _, t := range hist {
		if env.Repo != 0 && t.Repo != env.Repo {
			continue
		}
		if t.To < t.From {
			out = append(out, Violation{Check: "I4-monotonic-apply", Repo: t.Repo, Node: t.Node,
				Evidence: fmt.Sprintf("applied_generation went %d -> %d at %s", t.From, t.To, t.At.Format(time.RFC3339Nano))})
		}
	}
	return out, nil
}}
