// Package pitr repairs the cluster after a point-in-time recovery of PostgreSQL (M4.B3,
// docs/ops/pg-pitr.md). PostgreSQL goes back in time; the replicas don't. Those PostgreSQL
// now calls current may hold refs from the history that was lost, which breaks I2, and the
// routers would serve them. Resync finds them and commits a forward generation naming the
// diverged refs at PostgreSQL's values: Apply refuses it on a diverged replica, and the heal
// loop converges that replica to PostgreSQL's refs. Nothing moves backwards: not the
// generation (I4), and not a ref PostgreSQL has.
package pitr

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/hyperspike/gitdb/internal/invariant"
	"github.com/hyperspike/gitdb/internal/store"
	"github.com/hyperspike/gitdb/internal/transport"
)

// Diverged is a repo whose current replicas hold refs PostgreSQL never committed.
type Diverged struct {
	Repo       int64
	Generation int64
	Nodes      []string // replicas at Generation whose refs differ
	Refs       []string // names that differ on any of them
}

// Report is what Find saw.
type Report struct {
	Diverged    []Diverged
	Unreachable []string // "repo/node" replicas that couldn't be read
	Checked     int      // replicas compared
}

// Find compares every healthy replica at its repo's generation with PostgreSQL's refs (repo
// 0 means every repo). Run it with writes stopped: a push landing meanwhile looks like a
// divergence for the moment it takes to apply.
func Find(ctx context.Context, db *pgxpool.Pool, nodes invariant.Nodes, repo int64) (Report, error) {
	var rep Report
	rows, err := db.Query(ctx, `SELECT r.id, r.generation, rp.node_id FROM repos r
		  JOIN replicas rp ON rp.repo_id = r.id AND rp.state = 'healthy' AND rp.applied_generation = r.generation
		  JOIN nodes n ON n.id = rp.node_id AND n.state <> 'dead'
		 WHERE r.deleted_at IS NULL AND ($1 = 0 OR r.id = $1)
		 ORDER BY r.id, rp.node_id`, repo)
	if err != nil {
		return rep, err
	}
	type replica struct {
		repo, gen int64
		node      string
	}
	reps, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (replica, error) {
		var x replica
		return x, r.Scan(&x.repo, &x.gen, &x.node)
	})
	if err != nil {
		return rep, err
	}
	rs := store.ReconcilerStore{Pool: db}
	byRepo := map[int64]*Diverged{}
	pg := map[int64]map[string]string{}
	for _, r := range reps {
		want, ok := pg[r.repo]
		if !ok {
			gen, refs, err := rs.CurrentRefs(ctx, transport.RepoID(r.repo))
			if err != nil {
				return rep, err
			}
			if int64(gen) != r.gen {
				continue // moved since: a push, so writes aren't stopped; the next run sees it
			}
			pg[r.repo], want = refs, refs
		}
		local, err := nodes.Refs(ctx, r.node, r.repo)
		if errors.Is(err, invariant.ErrUnavailable) {
			rep.Unreachable = append(rep.Unreachable, fmt.Sprintf("%d/%s", r.repo, r.node))
			continue
		}
		if err != nil {
			return rep, fmt.Errorf("refs of repo %d on %s: %w", r.repo, r.node, err)
		}
		rep.Checked++
		var diff []string
		for name := range joinKeys(want, local) {
			if want[name] != local[name] {
				diff = append(diff, name)
			}
		}
		if len(diff) == 0 {
			continue
		}
		d := byRepo[r.repo]
		if d == nil {
			d = &Diverged{Repo: r.repo, Generation: r.gen}
			byRepo[r.repo] = d
		}
		d.Nodes = append(d.Nodes, r.node)
		for _, n := range diff {
			if !slices.Contains(d.Refs, n) {
				d.Refs = append(d.Refs, n)
			}
		}
	}
	for _, id := range slices.Sorted(maps.Keys(byRepo)) {
		d := byRepo[id]
		slices.Sort(d.Refs)
		rep.Diverged = append(rep.Diverged, *d)
	}
	return rep, nil
}

func joinKeys(a, b map[string]string) map[string]struct{} {
	out := make(map[string]struct{}, len(a)+len(b))
	for k := range a {
		out[k] = struct{}{}
	}
	for k := range b {
		out[k] = struct{}{}
	}
	return out
}

// Resync commits the forward generation for d. The replicas then heal to it.
func Resync(ctx context.Context, db *pgxpool.Pool, d Diverged) (int64, error) {
	gen, err := store.ReconcilerStore{Pool: db}.CommitResync(ctx, transport.RepoID(d.Repo), transport.Generation(d.Generation), d.Refs)
	return int64(gen), err
}
