package node

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"sync"
	"time"

	"github.com/jonboulle/clockwork"

	"github.com/hyperspike/gitdb/internal/failpoint"
	"github.com/hyperspike/gitdb/internal/gitexec"
	"github.com/hyperspike/gitdb/internal/transport"
)

// MaintConfig configures per-node maintenance (design §8.1).
type MaintConfig struct {
	// Workers bounds concurrent maintenance processes (maint_workers_per_disk); 0 means 2.
	Workers int
	// PruneGrace is how old an unreachable object must be before it is deleted
	// (prune_grace); 0 means 14 days.
	PruneGrace time.Duration
	// Clock drives the scheduler; nil is the real clock.
	Clock clockwork.Clock
	// Debounce is how long a repo must go without an Apply before its multi-pack index is
	// rewritten, and how often the scheduler looks; 0 means 10s.
	Debounce time.Duration
}

// The §8.1 triggers.
const (
	maxPacks       = 15
	maxLoose       = 1000
	geometricEvery = time.Hour
	graphEvery     = 24 * time.Hour
)

// maintState is what the scheduler knows about a repo it has written to since it started.
// Repos nobody writes need no light maintenance; the reconciler drives the weekly one.
type maintState struct {
	written   time.Time
	midxDue   bool
	geometric time.Time
	graph     time.Time
}

type maintSched struct {
	mu    sync.Mutex
	repos map[transport.RepoID]*maintState
	sem   chan struct{}
	locks keyedMutex // serialises maintenance per repo
}

func (c *MaintConfig) defaults() {
	if c.Workers <= 0 {
		c.Workers = 2
	}
	if c.PruneGrace <= 0 {
		c.PruneGrace = 14 * 24 * time.Hour
	}
	if c.Clock == nil {
		c.Clock = clockwork.NewRealClock()
	}
	if c.Debounce <= 0 {
		c.Debounce = 10 * time.Second
	}
}

func newMaintSched(workers int) *maintSched {
	return &maintSched{
		repos: map[transport.RepoID]*maintState{},
		sem:   make(chan struct{}, workers),
		locks: keyedMutex{m: map[transport.RepoID]*lockEntry{}},
	}
}

// touched records an Apply: the repo's multi-pack index is due once writes pause.
func (n *Node) touched(repo transport.RepoID) {
	now := n.cfg.Maint.Clock.Now()
	m := n.maint
	m.mu.Lock()
	defer m.mu.Unlock()
	st := m.repos[repo]
	if st == nil {
		st = &maintState{geometric: now, graph: now}
		m.repos[repo] = st
	}
	st.written, st.midxDue = now, true
}

// RunMaintenanceLoop runs the per-node triggers of design §8.1 until ctx ends.
func (n *Node) RunMaintenanceLoop(ctx context.Context) error {
	t := n.cfg.Maint.Clock.NewTicker(n.cfg.Maint.Debounce)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-t.Chan():
			n.maintPass(ctx)
		}
	}
}

type maintJob struct {
	repo                   transport.RepoID
	midx, geometric, graph bool
}

// maintPass runs what is due, at most Workers at a time, and waits for it.
func (n *Node) maintPass(ctx context.Context) {
	now := n.cfg.Maint.Clock.Now()
	debounce := n.cfg.Maint.Debounce
	var jobs []maintJob
	m := n.maint
	m.mu.Lock()
	for repo, st := range m.repos {
		j := maintJob{repo: repo}
		if st.midxDue && now.Sub(st.written) >= debounce {
			j.midx = true
		}
		if st.written.After(st.geometric) && now.Sub(st.geometric) >= geometricEvery {
			j.geometric = true
		}
		if st.written.After(st.graph) && now.Sub(st.graph) >= graphEvery {
			j.graph = true
		}
		switch {
		case j.midx || j.geometric || j.graph:
			jobs = append(jobs, j)
		case !st.midxDue && now.Sub(st.written) > graphEvery && !st.written.After(st.graph):
			delete(m.repos, repo) // idle and caught up
		}
	}
	m.mu.Unlock()

	var wg sync.WaitGroup
	for _, j := range jobs {
		select {
		case m.sem <- struct{}{}:
		case <-ctx.Done():
			wg.Wait()
			return
		}
		wg.Add(1)
		go func() {
			defer func() { <-m.sem; wg.Done() }()
			if err := n.lightMaint(ctx, j, now); err != nil && ctx.Err() == nil {
				n.cfg.Log.WarnContext(ctx, "maintenance failed", "repo", int64(j.repo), "err", err)
			}
		}()
	}
	wg.Wait()
}

// lightMaint runs a repo's due light tasks: after writes, the multi-pack index, or a
// geometric repack when packs (or loose objects) pile up; hourly a geometric repack; daily a
// commit-graph.
func (n *Node) lightMaint(ctx context.Context, j maintJob, now time.Time) error {
	unlock := n.maint.locks.lock(j.repo)
	defer unlock()
	dir, err := n.repoExists(j.repo)
	if err != nil {
		n.maint.mu.Lock()
		delete(n.maint.repos, j.repo)
		n.maint.mu.Unlock()
		return nil //nolint:nilerr // deleted or moved away: nothing to maintain
	}
	git := n.cfg.Git
	done := func(f func(*maintState)) {
		n.maint.mu.Lock()
		if st := n.maint.repos[j.repo]; st != nil {
			f(st)
		}
		n.maint.mu.Unlock()
	}
	if j.midx {
		done(func(st *maintState) { st.midxDue = false })
		c, err := git.CountObjects(ctx, dir)
		if err != nil {
			return err
		}
		switch {
		case c.Packs > maxPacks || c.Loose > maxLoose:
			j.geometric = true
			j.graph = j.graph || c.Loose > maxLoose
		default:
			if err := git.WriteMIDX(ctx, dir); err != nil {
				return err
			}
		}
	}
	if j.geometric {
		if err := git.GeometricRepack(ctx, dir); err != nil {
			return err
		}
		done(func(st *maintState) { st.geometric = now })
	}
	if j.graph {
		if err := git.WriteCommitGraph(ctx, dir); err != nil {
			return err
		}
		done(func(st *maintState) { st.graph = now })
	}
	return nil
}

// RunMaintenance implements transport.NodeServer: one maintenance task now, as the reconciler
// asks (design §8.1). MaintFullRepack and MaintPrune are the weekly cruft repack and prune,
// which only a current replica runs (I5). It returns the replica's applied generation.
func (n *Node) RunMaintenance(ctx context.Context, repo transport.RepoID, task transport.MaintenanceTask, _ transport.Generation) (transport.Generation, error) {
	if err := n.inject(ctx, false); err != nil {
		return 0, err
	}
	if err := n.recoverOnce(ctx, repo); err != nil {
		return 0, err
	}
	dir, err := n.repoExists(repo)
	if err != nil {
		return 0, err
	}
	select {
	case n.maint.sem <- struct{}{}:
	case <-ctx.Done():
		return 0, ctx.Err()
	}
	defer func() { <-n.maint.sem }()
	unlock := n.maint.locks.lock(repo)
	defer unlock()
	git := n.cfg.Git
	switch task {
	case transport.MaintGeometricRepack:
		err = git.GeometricRepack(ctx, dir)
	case transport.MaintCommitGraph:
		err = git.WriteCommitGraph(ctx, dir)
	case transport.MaintPackRefs:
		err = n.packRefs(ctx, repo, dir)
	case transport.MaintFullRepack, transport.MaintPrune:
		if err = n.weekly(ctx, repo, dir); err == nil {
			n.recordBytes(ctx, repo, dir)
		}
	default:
		err = fmt.Errorf("%w: unknown maintenance task %d", transport.ErrRejected, task)
	}
	if err != nil {
		return 0, err
	}
	return n.cfg.Store.Applied(ctx, repo)
}

// recordBytes measures the repo on disk once the weekly repack has compacted it, for the
// reconciler's space moves. A failure is logged, not returned: the maintenance itself is done,
// and the size is only a hint.
func (n *Node) recordBytes(ctx context.Context, repo transport.RepoID, dir string) {
	b, err := dirBytes(dir)
	if err == nil {
		err = n.cfg.Store.SetReplicaBytes(ctx, repo, b)
	}
	if err != nil && ctx.Err() == nil {
		n.cfg.Log.WarnContext(ctx, "recording replica size failed", "repo", int64(repo), "err", err)
	}
}

// dirBytes is the apparent size of the regular files under dir. Files that vanish while it
// walks (a concurrent repack's old packs) are skipped.
func dirBytes(dir string) (int64, error) {
	var total int64
	err := filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return err
		}
		if !d.Type().IsRegular() {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return err
		}
		total += info.Size()
		return nil
	})
	return total, err
}

// weekly is the cruft repack and prune (design §8.1). A lagging replica may hold promoted
// packs for generations it hasn't applied, which its refs don't reach but PostgreSQL's do, so
// it never runs on one (I5): the prune guard checks applied_generation = repos.generation
// before the repack and again, under the repo lock that Promote and Apply take, immediately
// before the prune.
//
// The repack itself runs without that lock. It deletes only the packs that existed when it
// started, and objects that were unreachable then (a pack promoted just before, say) land in
// the cruft pack with their mtime and survive prune_grace.
func (n *Node) weekly(ctx context.Context, repo transport.RepoID, dir string) error {
	expire := gitexec.Expiry(n.cfg.Maint.PruneGrace)
	if err := n.pruneGuard(ctx, repo); err != nil {
		return err
	}
	if err := n.cfg.Git.CruftRepack(ctx, dir, expire); err != nil {
		return err
	}
	if err := n.pruneLocked(ctx, repo, dir, expire); err != nil {
		return err
	}
	if err := n.cfg.Git.WriteMIDX(ctx, dir); err != nil {
		return err
	}
	if err := n.cfg.Git.WriteCommitGraph(ctx, dir); err != nil {
		return err
	}
	return n.packRefs(ctx, repo, dir)
}

// packRefs compacts the reftable stack under the repo lock: a compaction that meets Apply's
// ref transaction fails on the stack's lock.
func (n *Node) packRefs(ctx context.Context, repo transport.RepoID, dir string) error {
	unlock := n.locks.lock(repo)
	defer unlock()
	return n.cfg.Git.PackRefs(ctx, dir)
}

func (n *Node) pruneLocked(ctx context.Context, repo transport.RepoID, dir, expire string) error {
	unlock := n.locks.lock(repo)
	defer unlock()
	if err := n.pruneGuard(ctx, repo); err != nil {
		return err
	}
	if err := failpoint.Inject(failpoint.WithScope(ctx, string(n.cfg.ID)), failpoint.NodeMaintBeforePrune); err != nil {
		return err
	}
	return n.cfg.Git.Prune(ctx, dir, expire)
}

func (n *Node) pruneGuard(ctx context.Context, repo transport.RepoID) error {
	applied, gen, err := n.cfg.Store.PruneGuard(ctx, repo)
	if err != nil {
		return err
	}
	if applied != gen {
		n.cfg.Log.InfoContext(ctx, "prune guard: replica is behind, not pruning", "repo", int64(repo), "applied", int64(applied), "generation", int64(gen))
		return fmt.Errorf("%w: repo %d is applied to generation %d of %d; a lagging replica doesn't prune (I5)", transport.ErrConflict, repo, applied, gen)
	}
	return nil
}
