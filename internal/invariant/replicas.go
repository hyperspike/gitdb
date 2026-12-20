package invariant

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/hyperspike/gitdb/internal/reflog"
)

// Nodes reads replicas' repos for I1 and I2. The test cluster reads node data directories
// directly; gitdb-admin check --full goes through the nodes' UploadPack RPC (Remote).
type Nodes interface {
	// Refs returns the replica's refs, name to hex object id. HEAD is not a ref here.
	Refs(ctx context.Context, node string, repo int64) (map[string]string, error)
	// Closure returns nil when the replica holds every object reachable from tips, and an
	// error wrapping ErrMissing when it doesn't.
	Closure(ctx context.Context, node string, repo int64, tips []string) error
}

var (
	// ErrMissing means a replica lacks objects (I1).
	ErrMissing = errors.New("objects missing")
	// ErrUnavailable means a node couldn't be asked; the replica is skipped, not failed.
	ErrUnavailable = errors.New("node unavailable")
)

type replicaRow struct {
	repo    int64
	node    string
	applied int64
}

func healthyReplicas(ctx context.Context, env Env) ([]replicaRow, error) {
	rows, err := env.DB.Query(ctx, `
		SELECT r.repo_id, r.node_id, r.applied_generation
		  FROM replicas r JOIN repos p ON p.id = r.repo_id
		 WHERE r.state = 'healthy' AND p.deleted_at IS NULL AND p.tier = 'hot'
		   AND ($1 = 0 OR r.repo_id = $1)
		 ORDER BY r.repo_id, r.node_id`, env.Repo)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []replicaRow
	for rows.Next() {
		var x replicaRow
		if err := rows.Scan(&x.repo, &x.node, &x.applied); err != nil {
			return nil, err
		}
		out = append(out, x)
	}
	return out, rows.Err()
}

func appliedOf(ctx context.Context, env Env, repo int64, node string) (int64, error) {
	rows, err := env.DB.Query(ctx, `SELECT applied_generation FROM replicas WHERE repo_id = $1 AND node_id = $2`, repo, node)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	var g int64 = -1
	for rows.Next() {
		if err := rows.Scan(&g); err != nil {
			return 0, err
		}
	}
	return g, rows.Err()
}

// pgRefs returns PostgreSQL's refs for repo and the generation they are at, read in one
// statement so they're consistent.
func pgRefs(ctx context.Context, env Env, repo int64) (int64, map[string]string, error) {
	rows, err := env.DB.Query(ctx, `SELECT p.generation, r.name, r.target
		FROM repos p LEFT JOIN refs r ON r.repo_id = p.id WHERE p.id = $1`, repo)
	if err != nil {
		return 0, nil, err
	}
	defer rows.Close()
	var gen int64
	refs := map[string]string{}
	for rows.Next() {
		var name *string
		var target []byte
		if err := rows.Scan(&gen, &name, &target); err != nil {
			return 0, nil, err
		}
		if name != nil {
			refs[*name] = hex.EncodeToString(target)
		}
	}
	return gen, refs, rows.Err()
}

// refsAt rewinds refs (at generation cur) to generation g by undoing ref_log entries g+1..cur.
func refsAt(ctx context.Context, env Env, repo int64, refs map[string]string, cur, g int64) (map[string]string, error) {
	out := maps.Clone(refs)
	if g >= cur {
		return out, nil
	}
	rows, err := env.DB.Query(ctx, `SELECT generation, updates FROM ref_log
		WHERE repo_id = $1 AND generation > $2 AND generation <= $3 ORDER BY generation DESC`, repo, g, cur)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	want := cur
	for rows.Next() {
		var gen int64
		var raw []byte
		if err := rows.Scan(&gen, &raw); err != nil {
			return nil, err
		}
		if gen != want {
			return nil, fmt.Errorf("ref_log of repo %d has no generation %d", repo, want)
		}
		want--
		ups, err := reflog.Decode(raw)
		if err != nil {
			return nil, err
		}
		for _, u := range reflog.Refs(ups) {
			if u.Old == "" {
				delete(out, u.Name)
			} else {
				out[u.Name] = u.Old
			}
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if want != g {
		return nil, fmt.Errorf("ref_log of repo %d stops at generation %d, need %d", repo, want+1, g+1)
	}
	return out, nil
}

func diffRefs(want, got map[string]string) string {
	var d []string
	for _, n := range slices.Sorted(maps.Keys(want)) {
		if got[n] != want[n] {
			d = append(d, fmt.Sprintf("%s: pg %s, node %s", n, short(want[n]), short(got[n])))
		}
	}
	for _, n := range slices.Sorted(maps.Keys(got)) {
		if _, ok := want[n]; !ok {
			d = append(d, fmt.Sprintf("%s: not in pg, node %s", n, short(got[n])))
		}
	}
	return strings.Join(d, "; ")
}

func short(h string) string {
	if h == "" {
		return "(absent)"
	}
	return h[:min(len(h), 12)]
}

// LocalRefs is I2: a healthy replica's local refs are exactly PostgreSQL's refs at its
// applied_generation (design §3). A replica that applies while being read is read again, and
// so is a mismatch: a node moves its local refs before it records the new applied_generation,
// so for a moment its refs are ahead of what PostgreSQL says it applied.
var LocalRefs = Check{Name: "I2-local-refs", Run: func(ctx context.Context, env Env) ([]Violation, error) {
	if env.Nodes == nil {
		return nil, nil
	}
	reps, err := healthyReplicas(ctx, env)
	if err != nil {
		return nil, err
	}
	var out []Violation
	for _, rep := range reps {
		var v *Violation
		for attempt := 0; attempt < 3; attempt++ {
			before, err := appliedOf(ctx, env, rep.repo, rep.node)
			if err != nil {
				return nil, err
			}
			local, err := env.Nodes.Refs(ctx, rep.node, rep.repo)
			if errors.Is(err, ErrUnavailable) {
				v = nil
				break
			}
			if err != nil {
				return nil, fmt.Errorf("refs of repo %d on %s: %w", rep.repo, rep.node, err)
			}
			after, err := appliedOf(ctx, env, rep.repo, rep.node)
			if err != nil {
				return nil, err
			}
			if after != before {
				continue // an Apply landed while we read; look again
			}
			cur, refs, err := pgRefs(ctx, env, rep.repo)
			if err != nil {
				return nil, err
			}
			want, err := refsAt(ctx, env, rep.repo, refs, cur, after)
			if err != nil {
				return nil, err
			}
			v = nil
			if d := diffRefs(want, local); d != "" {
				v = &Violation{Check: "I2-local-refs", Repo: rep.repo, Node: rep.node,
					Evidence: fmt.Sprintf("at applied_generation %d: %s", after, d)}
				if attempt < 2 {
					select {
					case <-ctx.Done():
						return nil, ctx.Err()
					case <-time.After(250 * time.Millisecond):
					}
					continue
				}
			}
			break
		}
		if v != nil {
			out = append(out, *v)
		}
	}
	return out, nil
}}

// ObjectsOnQuorum is I1: every object reachable from PostgreSQL's refs is on at least Quorum
// replicas (design §3). It is checked tip by tip: each push's preparing replicas check the
// connectivity of its new tips, so every tip's whole closure is on at least Quorum replicas.
// Requiring Quorum replicas that each hold every tip at once would be stronger than I1: two
// concurrent pushes to different refs may promote on {n1, n3} and {n2, n3}, which puts every
// object on two replicas but everything on only one.
var ObjectsOnQuorum = Check{Name: "I1-objects-on-quorum", Run: func(ctx context.Context, env Env) ([]Violation, error) {
	if env.Nodes == nil {
		return nil, nil
	}
	q := env.Quorum
	if q <= 0 {
		q = 2
	}
	reps, err := healthyReplicas(ctx, env)
	if err != nil {
		return nil, err
	}
	byRepo := map[int64][]string{}
	for _, r := range reps {
		byRepo[r.repo] = append(byRepo[r.repo], r.node)
	}
	var out []Violation
	for _, repo := range slices.Sorted(maps.Keys(byRepo)) {
		_, refs, err := pgRefs(ctx, env, repo)
		if err != nil {
			return nil, err
		}
		if len(refs) == 0 {
			continue
		}
		names := map[string]string{} // tip to a ref naming it, for the evidence
		for _, name := range slices.Sorted(maps.Keys(refs)) {
			if _, ok := names[refs[name]]; !ok {
				names[refs[name]] = name
			}
		}
		for _, tip := range slices.Compact(slices.Sorted(maps.Values(refs))) {
			have, unknown := 0, 0
			var missing []string
			for _, node := range byRepo[repo] {
				err := env.Nodes.Closure(ctx, node, repo, []string{tip})
				switch {
				case err == nil:
					have++
				case errors.Is(err, ErrUnavailable):
					unknown++
				case errors.Is(err, ErrMissing):
					missing = append(missing, node)
				default:
					return nil, fmt.Errorf("objects of repo %d on %s: %w", repo, node, err)
				}
			}
			if have < q && have+unknown >= q {
				continue // can't tell while nodes are down
			}
			if have < q {
				out = append(out, Violation{Check: "I1-objects-on-quorum", Repo: repo,
					Evidence: fmt.Sprintf("%s (%s): %d replicas hold everything it reaches, need %d (missing on %s)",
						names[tip], tip, have, q, strings.Join(missing, ", "))})
			}
		}
	}
	return out, nil
}}
