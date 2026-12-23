package store

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/hyperspike/gitdb/internal/placement"
	"github.com/hyperspike/gitdb/internal/reconciler"
	"github.com/hyperspike/gitdb/internal/transport"
)

// ReconcilerStore is reconciler.Store over PostgreSQL, run as gitdb_reconciler. Its RLS
// policies are USING (true) table by table (design §11.7), so no org context is needed.
type ReconcilerStore struct {
	Pool *pgxpool.Pool
}

var _ reconciler.Store = ReconcilerStore{}

// MarkDead implements reconciler.Store.
func (s ReconcilerStore) MarkDead(ctx context.Context, age time.Duration) ([]string, error) {
	rows, err := s.Pool.Query(ctx, `UPDATE nodes SET state = 'dead'
		WHERE state <> 'dead' AND last_heartbeat < now() - $1 * interval '1 microsecond' RETURNING id`, age.Microseconds())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// AbortStale implements reconciler.Store.
func (s ReconcilerStore) AbortStale(ctx context.Context, age time.Duration) (int64, error) {
	tag, err := s.Pool.Exec(ctx, `UPDATE txns SET state = 'aborted', finished_at = now()
		WHERE state IN ('preparing', 'promoted') AND started_at < now() - $1 * interval '1 microsecond' - open_for`, age.Microseconds())
	return tag.RowsAffected(), err
}

// Lagging implements reconciler.Store. A replica counts as lagging from when it fell behind:
// the commit of applied_generation + 1, or its own last change if that is later (a replica
// just added for seeding). That ref_log row may be pruned, in which case it has been behind
// for a long time.
func (s ReconcilerStore) Lagging(ctx context.Context, lag, alive time.Duration, quorum, limit int) ([]reconciler.Lag, error) {
	rows, err := s.Pool.Query(ctx, `
		WITH cur AS (
		  SELECT r.repo_id, count(*) FILTER (WHERE r.state = 'healthy' AND r.applied_generation = p.generation) AS current
		    FROM replicas r JOIN repos p ON p.id = r.repo_id
		   GROUP BY r.repo_id
		)
		SELECT r.repo_id, r.node_id, r.state, r.applied_generation, p.generation
		  FROM replicas r
		  JOIN repos p ON p.id = r.repo_id
		  JOIN nodes n ON n.id = r.node_id
		  JOIN cur c ON c.repo_id = r.repo_id
		 WHERE r.state IN ('healthy', 'healing')
		   AND p.deleted_at IS NULL AND p.tier = 'hot'
		   AND n.state <> 'dead' AND n.last_heartbeat > now() - $2 * interval '1 microsecond'
		   AND (r.applied_generation < p.generation OR r.state = 'healing')
		   AND GREATEST(r.updated_at,
		         COALESCE((SELECT l.committed_at FROM ref_log l
		                    WHERE l.repo_id = r.repo_id AND l.generation = r.applied_generation + 1),
		                  '-infinity')) < now() - $1 * interval '1 microsecond'
		 ORDER BY (c.current < $3) DESC, r.repo_id, r.node_id
		 LIMIT $4`, lag.Microseconds(), alive.Microseconds(), quorum, limit)
	if err != nil {
		return nil, err
	}
	var lags []reconciler.Lag
	var repos []int64
	for rows.Next() {
		var l reconciler.Lag
		var repo, applied, target int64
		var node string
		if err := rows.Scan(&repo, &node, &l.State, &applied, &target); err != nil {
			rows.Close()
			return nil, err
		}
		l.Repo, l.Node, l.Applied, l.Target = transport.RepoID(repo), transport.NodeID(node), transport.Generation(applied), transport.Generation(target)
		lags = append(lags, l)
		repos = append(repos, repo)
	}
	rows.Close()
	if err := rows.Err(); err != nil || len(lags) == 0 {
		return lags, err
	}
	sib, err := s.Pool.Query(ctx, `
		SELECT r.repo_id, r.node_id, r.applied_generation, n.active_upload_packs + n.bulk_queue_depth
		  FROM replicas r JOIN nodes n ON n.id = r.node_id
		 WHERE r.repo_id = ANY($1) AND r.state = 'healthy'
		   AND n.state <> 'dead' AND n.last_heartbeat > now() - $2 * interval '1 microsecond'`, repos, alive.Microseconds())
	if err != nil {
		return nil, err
	}
	defer sib.Close()
	by := map[transport.RepoID][]reconciler.Sibling{}
	for sib.Next() {
		var repo, applied int64
		var node string
		var load int32
		if err := sib.Scan(&repo, &node, &applied, &load); err != nil {
			return nil, err
		}
		by[transport.RepoID(repo)] = append(by[transport.RepoID(repo)],
			reconciler.Sibling{Node: transport.NodeID(node), Applied: transport.Generation(applied), Load: load})
	}
	if err := sib.Err(); err != nil {
		return nil, err
	}
	for i := range lags {
		lags[i].Siblings = by[lags[i].Repo]
	}
	return lags, nil
}

// AddReplacements implements reconciler.Store (M2.C3, design §7 "Replace replicas"). For each
// repo with a replica on a dead or draining node and fewer than rf replicas on active nodes,
// it adds one healing replica on an active node that is alive, holds no row for the repo and
// has fewer than perTarget seeds in flight, chosen by placement.Pick against the replicas
// that stay: another zone, then another host, then the most free space. Repos below quorum
// go first.
func (s ReconcilerStore) AddReplacements(ctx context.Context, rf, quorum, perTarget int, alive time.Duration, limit int) ([]reconciler.Placement, error) {
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	// One planner at a time; the reconciler is a single leader, but be safe against a
	// second one during a lock handover.
	if _, err := tx.Exec(ctx, `LOCK TABLE replicas IN SHARE ROW EXCLUSIVE MODE`); err != nil {
		return nil, err
	}
	rows, err := tx.Query(ctx, `
		WITH needy AS (
		  SELECT r.repo_id FROM replicas r JOIN nodes n ON n.id = r.node_id
		   WHERE r.state <> 'removing' AND n.state IN ('dead', 'draining')
		   GROUP BY r.repo_id
		)
		SELECT p.id,
		       (SELECT count(*) FROM replicas r JOIN nodes n ON n.id = r.node_id
		         WHERE r.repo_id = p.id AND r.state <> 'removing' AND n.state = 'active') AS good,
		       (SELECT count(*) FROM replicas r JOIN nodes n ON n.id = r.node_id
		         WHERE r.repo_id = p.id AND r.state = 'healthy' AND n.state <> 'dead'
		           AND r.applied_generation = p.generation) AS current
		  FROM needy JOIN repos p ON p.id = needy.repo_id
		 WHERE p.deleted_at IS NULL
		 ORDER BY 3 < $1 DESC, p.id
		 LIMIT $2`, quorum, limit)
	if err != nil {
		return nil, err
	}
	var repos []int64
	for rows.Next() {
		var repo, good, current int64
		if err := rows.Scan(&repo, &good, &current); err != nil {
			rows.Close()
			return nil, err
		}
		if good < int64(rf) {
			repos = append(repos, repo)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil || len(repos) == 0 {
		return nil, err
	}
	p, err := loadPlanner(ctx, tx, alive, repos)
	if err != nil {
		return nil, err
	}
	var placed []reconciler.Placement
	for _, repo := range repos {
		c, ok := p.pick(repo, perTarget)
		if !ok {
			continue
		}
		if err := p.place(ctx, tx, repo, c, ""); err != nil {
			return nil, err
		}
		placed = append(placed, reconciler.Placement{Repo: transport.RepoID(repo), Node: transport.NodeID(c.ID)})
	}
	return placed, tx.Commit(ctx)
}

// AddMissingReplicas implements reconciler.Store. It aggregates every live repo, so the
// reconciler runs it at most once a minute; with fewer than two active nodes there is nowhere
// to add one, and it reads nothing more (single-node mode, M5.S1).
func (s ReconcilerStore) AddMissingReplicas(ctx context.Context, rf, perTarget int, alive time.Duration, limit int) ([]reconciler.Placement, error) {
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var active int64
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM nodes WHERE state = 'active'`).Scan(&active); err != nil || active < 2 {
		return nil, err
	}
	if _, err := tx.Exec(ctx, `LOCK TABLE replicas IN SHARE ROW EXCLUSIVE MODE`); err != nil {
		return nil, err
	}
	// A repo needs a healthy replica to seed from; one with a replica on a dead or draining
	// node is AddReplacements' to fix.
	rows, err := tx.Query(ctx, `
		SELECT p.id, g.good
		  FROM repos p
		  JOIN (SELECT r.repo_id,
		               count(*) FILTER (WHERE n.state = 'active') AS good,
		               count(*) FILTER (WHERE n.state = 'active' AND r.state = 'healthy' AND r.lost_at IS NULL) AS sources,
		               count(*) FILTER (WHERE n.state IN ('dead', 'draining')) AS bad
		          FROM replicas r JOIN nodes n ON n.id = r.node_id
		         WHERE r.state <> 'removing'
		         GROUP BY r.repo_id) g ON g.repo_id = p.id
		 WHERE p.deleted_at IS NULL AND p.tier = 'hot' AND g.good < $1 AND g.sources > 0 AND g.bad = 0
		 ORDER BY p.id
		 LIMIT $2`, rf, limit)
	if err != nil {
		return nil, err
	}
	need := map[int64]int{}
	var repos []int64
	for rows.Next() {
		var repo, good int64
		if err := rows.Scan(&repo, &good); err != nil {
			rows.Close()
			return nil, err
		}
		repos = append(repos, repo)
		need[repo] = rf - int(good)
	}
	rows.Close()
	if err := rows.Err(); err != nil || len(repos) == 0 {
		return nil, err
	}
	p, err := loadPlanner(ctx, tx, alive, repos)
	if err != nil {
		return nil, err
	}
	var placed []reconciler.Placement
	for _, repo := range repos {
		for range need[repo] {
			c, ok := p.pick(repo, perTarget)
			if !ok {
				break
			}
			if err := p.place(ctx, tx, repo, c, ""); err != nil {
				return nil, err
			}
			placed = append(placed, reconciler.Placement{Repo: transport.RepoID(repo), Node: transport.NodeID(c.ID)})
		}
	}
	return placed, tx.Commit(ctx)
}

// hostKey is placement's host key in SQL: the host qualified by its zone, or the node's own id
// when its host is unknown.
const hostKey = `CASE WHEN n.host = '' THEN n.zone || chr(1) || chr(1) || n.id ELSE n.zone || chr(1) || n.host END`

// AddSpreadMoves implements reconciler.Store (design §7, "Placement"). It finds repos whose
// replicas on active nodes share a host, or span fewer zones than they could, where a live
// node would spread them further, and adds one healing replica there for each (placement.
// Better). Once it is current, FinishSeed gives up the worst-placed replica. Repos with a seed
// already in flight, or a replica on a dead or draining node (AddReplacements' work), wait.
func (s ReconcilerStore) AddSpreadMoves(ctx context.Context, perTarget int, alive time.Duration, limit int) ([]reconciler.Placement, error) {
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	// Nothing can be misplaced unless two active nodes share a host or there are two zones:
	// the case for every cluster that sets neither, at the cost of one small query.
	var shared bool
	if err := tx.QueryRow(ctx, `SELECT count(DISTINCT `+hostKey+`) < count(*) OR count(DISTINCT n.zone) > 1
		FROM nodes n WHERE n.state = 'active'`).Scan(&shared); err != nil || !shared {
		return nil, err
	}
	if _, err := tx.Exec(ctx, `LOCK TABLE replicas IN SHARE ROW EXCLUSIVE MODE`); err != nil {
		return nil, err
	}
	rows, err := tx.Query(ctx, `
		WITH live AS (
		  SELECT n.zone, `+hostKey+` AS hk FROM nodes n
		   WHERE n.state = 'active' AND n.last_heartbeat > now() - $1 * interval '1 microsecond'
		), nzones AS (
		  SELECT count(DISTINCT zone) AS n FROM live
		), spread AS (
		  SELECT r.repo_id, count(*) AS c, array_agg(DISTINCT `+hostKey+`) AS hosts,
		         array_agg(DISTINCT n.zone) AS zones, bool_or(r.state = 'healing') AS busy
		    FROM replicas r JOIN nodes n ON n.id = r.node_id JOIN repos p ON p.id = r.repo_id
		   WHERE r.state <> 'removing' AND n.state = 'active' AND p.deleted_at IS NULL
		   GROUP BY r.repo_id
		)
		SELECT s.repo_id FROM spread s, nzones z
		 WHERE NOT s.busy
		   AND NOT EXISTS (SELECT 1 FROM replicas r JOIN nodes n ON n.id = r.node_id
		                    WHERE r.repo_id = s.repo_id AND r.state <> 'removing' AND n.state <> 'active')
		   AND ((cardinality(s.hosts) < s.c AND EXISTS (SELECT 1 FROM live t WHERE t.hk <> ALL (s.hosts)))
		     OR (cardinality(s.zones) < least(s.c, z.n) AND EXISTS (SELECT 1 FROM live t WHERE t.zone <> ALL (s.zones))))
		 ORDER BY s.repo_id
		 LIMIT $2`, alive.Microseconds(), limit)
	if err != nil {
		return nil, err
	}
	repos, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil || len(repos) == 0 {
		return nil, err
	}
	p, err := loadPlanner(ctx, tx, alive, repos)
	if err != nil {
		return nil, err
	}
	var placed []reconciler.Placement
	for _, repo := range repos {
		c, ok := p.pick(repo, perTarget)
		if !ok || !placement.Better(p.keep(repo), c) {
			continue
		}
		if err := p.place(ctx, tx, repo, c, ""); err != nil {
			return nil, err
		}
		placed = append(placed, reconciler.Placement{Repo: transport.RepoID(repo), Node: transport.NodeID(c.ID)})
	}
	return placed, tx.Commit(ctx)
}

// repoBytes is a repo's size in SQL: its largest replica's, from each node's last weekly
// maintenance (migration 0024).
const repoBytes = `(SELECT max(b.bytes) FROM replicas b WHERE b.repo_id = r.repo_id)`

// AddSpaceMoves implements reconciler.Store (design §7, "Placement"). Disk use is compared
// as a share of capacity, over the active, alive nodes: a node more than threshold above the
// cluster's mean is full, and replicas move off it, fullest node first, onto nodes that stay at
// or below the mean with the repo added. Each move adds a healing replica naming the full node
// in move_from, and FinishSeed gives that replica up once the seed is current. A move must
// leave the repo spread at least as widely (placement.Swap). A node gives up no more than
// takes it down to the mean, so moves never send it below.
//
// A node's use counts what is in flight: the repos it is seeding count as on it, and those it
// is giving up (removing, or replaced by a seed) as gone. Repos with no size yet (no weekly
// maintenance), a seed in flight, or a replica on a dead or draining node wait.
func (s ReconcilerStore) AddSpaceMoves(ctx context.Context, threshold float64, perTarget int, alive time.Duration, limit int) ([]reconciler.Placement, error) {
	if threshold <= 0 || limit <= 0 {
		return nil, nil
	}
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `LOCK TABLE replicas IN SHARE ROW EXCLUSIVE MODE`); err != nil {
		return nil, err
	}
	p, err := loadNodes(ctx, tx, alive)
	if err != nil {
		return nil, err
	}
	// In-flight bytes per node: + seeds it takes, - replicas it gives up.
	rows, err := tx.Query(ctx, `
		SELECT r.node_id, sum(CASE WHEN r.state = 'healing' THEN `+repoBytes+` ELSE -`+repoBytes+` END)::bigint
		  FROM replicas r
		 WHERE r.state IN ('healing', 'removing')
		    OR (r.state <> 'removing' AND EXISTS (SELECT 1 FROM replicas h
		         WHERE h.repo_id = r.repo_id AND h.state = 'healing' AND h.move_from = r.node_id))
		 GROUP BY r.node_id`)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var id string
		var d *int64
		if err := rows.Scan(&id, &d); err != nil {
			rows.Close()
			return nil, err
		}
		if n := p.nodes[id]; n != nil && d != nil {
			n.used += *d
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	var used, capacity int64
	var live []*planNode
	for _, id := range p.ids {
		if n := p.nodes[id]; n.active && n.alive && n.capacity > 0 {
			used, capacity = used+n.used, capacity+n.capacity
			live = append(live, n)
		}
	}
	if len(live) < 2 {
		return nil, nil
	}
	mean := float64(used) / float64(capacity)
	share := func(n *planNode, extra int64) float64 { return float64(n.used+extra) / float64(n.capacity) }
	var full []*planNode
	for _, n := range live {
		if share(n, 0) > mean+threshold {
			full = append(full, n)
		}
	}
	slices.SortFunc(full, func(a, b *planNode) int { return cmp.Compare(share(b, 0), share(a, 0)) })

	var placed []reconciler.Placement
	for _, src := range full {
		excess := src.used - int64(mean*float64(src.capacity))
		rows, err := tx.Query(ctx, `
			SELECT r.repo_id, `+repoBytes+` AS bytes
			  FROM replicas r JOIN repos p ON p.id = r.repo_id
			 WHERE r.node_id = $1 AND r.state = 'healthy' AND p.deleted_at IS NULL
			   AND NOT EXISTS (SELECT 1 FROM replicas o WHERE o.repo_id = r.repo_id AND o.state = 'healing')
			   AND NOT EXISTS (SELECT 1 FROM replicas o JOIN nodes n ON n.id = o.node_id
			                    WHERE o.repo_id = r.repo_id AND o.state <> 'removing' AND n.state <> 'active')
			   AND `+repoBytes+` BETWEEN 1 AND $2
			 ORDER BY bytes DESC, r.repo_id
			 LIMIT $3`, src.ID, excess, limit-len(placed))
		if err != nil {
			return nil, err
		}
		type cand struct{ repo, bytes int64 }
		cands, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (cand, error) {
			var c cand
			err := r.Scan(&c.repo, &c.bytes)
			return c, err
		})
		if err != nil {
			return nil, err
		}
		if len(cands) == 0 {
			continue
		}
		repos := make([]int64, len(cands))
		for i, c := range cands {
			repos[i] = c.repo
		}
		if err := p.loadHeld(ctx, tx, repos); err != nil {
			return nil, err
		}
		for _, c := range cands {
			if c.bytes > excess {
				continue
			}
			keep := p.keep(c.repo)
			others := slices.DeleteFunc(slices.Clone(keep), func(n placement.Node) bool { return n.ID == src.ID })
			dst, ok := p.pickFrom(c.repo, perTarget, others, func(n *planNode) bool {
				return n != src && n.capacity > 0 && share(n, c.bytes) <= mean
			})
			if !ok || !placement.Swap(keep, src.ID, dst) {
				continue
			}
			if err := p.place(ctx, tx, c.repo, dst, src.ID); err != nil {
				return nil, err
			}
			p.nodes[dst.ID].used += c.bytes
			p.nodes[dst.ID].Free -= c.bytes
			src.used -= c.bytes
			src.Free += c.bytes
			excess -= c.bytes
			placed = append(placed, reconciler.Placement{Repo: transport.RepoID(c.repo), Node: transport.NodeID(dst.ID)})
		}
		if len(placed) >= limit {
			break
		}
	}
	return placed, tx.Commit(ctx)
}

// planner holds what placing replicas for a batch of repos needs: every node, and each repo's
// replica rows.
type planner struct {
	nodes map[string]*planNode
	ids   []string // nodes' ids, sorted, for a stable candidate order
	held  map[int64][]heldReplica
}

type planNode struct {
	placement.Node
	active, alive  bool
	inflight       int // healing replicas on it
	capacity, used int64
}

type heldReplica struct {
	node, state string
}

func loadPlanner(ctx context.Context, tx pgx.Tx, alive time.Duration, repos []int64) (*planner, error) {
	p, err := loadNodes(ctx, tx, alive)
	if err != nil {
		return nil, err
	}
	return p, p.loadHeld(ctx, tx, repos)
}

// loadNodes reads every node into a planner with no replicas yet.
func loadNodes(ctx context.Context, tx pgx.Tx, alive time.Duration) (*planner, error) {
	p := &planner{nodes: map[string]*planNode{}, held: map[int64][]heldReplica{}}
	rows, err := tx.Query(ctx, `
		SELECT n.id, n.zone, n.host, n.capacity_bytes, n.used_bytes, n.state = 'active',
		       n.last_heartbeat > now() - $1 * interval '1 microsecond',
		       (SELECT count(*) FROM replicas r WHERE r.node_id = n.id AND r.state = 'healing')
		  FROM nodes n ORDER BY n.id`, alive.Microseconds())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		n := &planNode{}
		if err := rows.Scan(&n.ID, &n.Zone, &n.Host, &n.capacity, &n.used, &n.active, &n.alive, &n.inflight); err != nil {
			return nil, err
		}
		n.Free = n.capacity - n.used
		p.nodes[n.ID] = n
		p.ids = append(p.ids, n.ID)
	}
	return p, rows.Err()
}

// loadHeld reads the replica rows of those of repos it hasn't yet.
func (p *planner) loadHeld(ctx context.Context, tx pgx.Tx, repos []int64) error {
	repos = slices.DeleteFunc(slices.Clone(repos), func(r int64) bool { _, ok := p.held[r]; return ok })
	if len(repos) == 0 {
		return nil
	}
	rows, err := tx.Query(ctx, `SELECT repo_id, node_id, state FROM replicas WHERE repo_id = ANY ($1)`, repos)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var repo int64
		var h heldReplica
		if err := rows.Scan(&repo, &h.node, &h.state); err != nil {
			return err
		}
		p.held[repo] = append(p.held[repo], h)
	}
	return rows.Err()
}

// keep is the repo's replicas that stay: not removing, on active nodes.
func (p *planner) keep(repo int64) []placement.Node {
	var out []placement.Node
	for _, h := range p.held[repo] {
		if n := p.nodes[h.node]; n != nil && n.active && h.state != "removing" {
			out = append(out, n.Node)
		}
	}
	return out
}

// pick chooses the repo's next node: alive, active, with no row for the repo, under perTarget
// seeds.
func (p *planner) pick(repo int64, perTarget int) (placement.Node, bool) {
	return p.pickFrom(repo, perTarget, p.keep(repo), nil)
}

// pickFrom is pick against held, among the nodes ok accepts (nil accepts all).
func (p *planner) pickFrom(repo int64, perTarget int, held []placement.Node, ok func(*planNode) bool) (placement.Node, bool) {
	var cands []placement.Node
	for _, id := range p.ids {
		n := p.nodes[id]
		if !n.active || !n.alive || n.inflight >= perTarget ||
			slices.ContainsFunc(p.held[repo], func(h heldReplica) bool { return h.node == id }) ||
			(ok != nil && !ok(n)) {
			continue
		}
		cands = append(cands, n.Node)
	}
	got := placement.Pick(cands, held, 1)
	if len(got) == 0 {
		return placement.Node{}, false
	}
	return got[0], true
}

// place adds the healing replica, and counts it against its node. from, when not empty, is the
// node whose replica it replaces (a space move): FinishSeed gives that one up.
func (p *planner) place(ctx context.Context, tx pgx.Tx, repo int64, c placement.Node, from string) error {
	if _, err := tx.Exec(ctx, `INSERT INTO replicas (repo_id, node_id, state, applied_generation, move_from)
		VALUES ($1, $2, 'healing', 0, NULLIF($3, ''))`, repo, c.ID, from); err != nil {
		return err
	}
	// A fork's new node joins its pool's replica set (design §8.2); the pool sync loop builds
	// the pool there. Until then the fork heals with its own full copy.
	if _, err := tx.Exec(ctx, `INSERT INTO pool_replicas (pool_id, node_id)
		SELECT pool_id, $2 FROM repos WHERE id = $1 AND pool_id IS NOT NULL ON CONFLICT DO NOTHING`, repo, c.ID); err != nil {
		return err
	}
	p.nodes[c.ID].inflight++
	p.held[repo] = append(p.held[repo], heldReplica{node: c.ID, state: "healing"})
	return nil
}

// FinishSeed implements reconciler.Store: once a healing replica is current, it becomes
// healthy, and in the same transaction one replica of the repo is given up: one on a dead
// (first) or draining node; or else the one a space move's seed replaces (move_from); or else,
// when the repo now has more than rf replicas on active nodes (a spread move's seed), the
// worst-placed of the others (placement.Worst).
func (s ReconcilerStore) FinishSeed(ctx context.Context, repo transport.RepoID, node transport.NodeID, rf int) (bool, error) {
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var from *string
	err = tx.QueryRow(ctx, `SELECT r.move_from FROM replicas r JOIN repos p ON p.id = r.repo_id
		 WHERE r.repo_id = $1 AND r.node_id = $2
		   AND r.state = 'healing' AND r.applied_generation >= p.generation
		   FOR UPDATE OF r`, int64(repo), string(node)).Scan(&from)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if _, err := tx.Exec(ctx, `UPDATE replicas SET state = 'healthy', updated_at = now(), move_from = NULL
		 WHERE repo_id = $1 AND node_id = $2`, int64(repo), string(node)); err != nil {
		return false, err
	}
	tag, err := tx.Exec(ctx, `UPDATE replicas SET state = 'removing', updated_at = now()
		 WHERE (repo_id, node_id) = (
		   SELECT r.repo_id, r.node_id FROM replicas r JOIN nodes n ON n.id = r.node_id
		    WHERE r.repo_id = $1 AND r.state <> 'removing' AND n.state IN ('dead', 'draining')
		    ORDER BY n.state = 'dead' DESC, r.node_id LIMIT 1)`, int64(repo))
	if err != nil {
		return false, err
	}
	if tag.RowsAffected() == 0 && from != nil {
		// A space move: the replica on the full node goes, if it is still there and the repo
		// keeps rf on active nodes without it.
		tag, err = tx.Exec(ctx, `UPDATE replicas r SET state = 'removing', updated_at = now()
			 WHERE r.repo_id = $1 AND r.node_id = $2 AND r.state <> 'removing'
			   AND (SELECT count(*) FROM replicas o JOIN nodes n ON n.id = o.node_id
			         WHERE o.repo_id = $1 AND o.state <> 'removing' AND n.state = 'active') > $3`,
			int64(repo), *from, rf)
		if err != nil {
			return false, err
		}
	}
	if tag.RowsAffected() == 0 {
		rows, err := tx.Query(ctx, `SELECT n.id, n.zone, n.host, n.capacity_bytes - n.used_bytes
			  FROM replicas r JOIN nodes n ON n.id = r.node_id
			 WHERE r.repo_id = $1 AND r.state <> 'removing' AND n.state = 'active'
			 ORDER BY n.id`, int64(repo))
		if err != nil {
			return false, err
		}
		set, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (placement.Node, error) {
			var n placement.Node
			err := r.Scan(&n.ID, &n.Zone, &n.Host, &n.Free)
			return n, err
		})
		if err != nil {
			return false, err
		}
		if w := placement.Worst(set, string(node)); len(set) > rf && w >= 0 {
			if _, err := tx.Exec(ctx, `UPDATE replicas SET state = 'removing', updated_at = now()
				 WHERE repo_id = $1 AND node_id = $2`, int64(repo), set[w].ID); err != nil {
				return false, err
			}
		}
	}
	return true, tx.Commit(ctx)
}

// SetNodeState is the operator's `gitdb-admin node drain|undrain|dead` (M2.L1), run as the
// migrator. drain: active → draining; undrain: draining → active; dead: any → dead. A dead
// node is never brought back here: its replicas have been, or are being, replaced.
func SetNodeState(ctx context.Context, dsn, id, action string) (string, error) {
	pool, err := Open(ctx, dsn)
	if err != nil {
		return "", err
	}
	defer pool.Close()
	return setNodeState(ctx, pool, id, action)
}

// setNodeState is SetNodeState on an open pool, as the migrator or gitdb_operator.
func setNodeState(ctx context.Context, pool *pgxpool.Pool, id, action string) (string, error) {
	from, to := map[string][]string{
		"drain": {"active"}, "undrain": {"draining"}, "dead": {"active", "draining"},
	}[action], map[string]string{"drain": "draining", "undrain": "active", "dead": "dead"}[action]
	if to == "" {
		return "", fmt.Errorf("store: unknown node action %q", action)
	}
	var prev string
	err := pgx.BeginTxFunc(ctx, pool, pgx.TxOptions{}, func(tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `SELECT state FROM nodes WHERE id = $1 FOR UPDATE`, id).Scan(&prev); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return fmt.Errorf("store: no node %q", id)
			}
			return err
		}
		if prev == to {
			return nil
		}
		if !slices.Contains(from, prev) {
			return fmt.Errorf("store: node %s is %s; %s needs it %s", id, prev, action, strings.Join(from, " or "))
		}
		if _, err := tx.Exec(ctx, `UPDATE nodes SET state = $2 WHERE id = $1`, id, to); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `INSERT INTO audit_log (org_id, actor_id, credential_id, action, target)
			VALUES (NULL, NULL, NULL, $1, jsonb_build_object('node', $2::text, 'from', $3::text))`, "node."+action, id, prev)
		return err
	})
	return prev, err
}
