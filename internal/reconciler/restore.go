package reconciler

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/hyperspike/gitdb/internal/keys"
	"github.com/hyperspike/gitdb/internal/objstore"
	"github.com/hyperspike/gitdb/internal/transport"
)

// ChainLink is one bundle of a backup chain.
type ChainLink struct {
	Backup
	Base transport.Generation // an incremental's base
	Key  string               // object key
}

// RestoreJob is a pending restore (gitdb-admin restore).
type RestoreJob struct {
	ID               int64
	Repo             transport.RepoID
	Org              int64
	ObjectFormat     string
	BackupGeneration transport.Generation
	PruneNewerRefs   bool
	// Rebuild restores a repo whose replicas are all lost (M4.G1): the chain is staged into
	// fresh repos on its replicas, and the commit names every ref of the backup.
	Rebuild     bool
	RequestedBy string
	Attempts    int
}

// RefChange is one ref a restore moves; an empty Old creates, an empty New deletes.
type RefChange struct {
	Name, Old, New string // hex
}

// RestoreStore is the restore loops' part of Store.
type RestoreStore interface {
	// Chain returns the backup chain ending at the latest backup at or below gen, full bundle
	// first; none if there is no backup that old.
	Chain(ctx context.Context, repo transport.RepoID, gen transport.Generation) ([]ChainLink, error)
	// RefsAt replays ref_log up to gen: the repo's refs at that generation, name → hex.
	RefsAt(ctx context.Context, repo transport.RepoID, gen transport.Generation) (map[string]string, error)
	// CurrentRefs returns the repo's generation and refs.
	CurrentRefs(ctx context.Context, repo transport.RepoID) (transport.Generation, map[string]string, error)
	// CurrentReplicas returns the nodes with a healthy replica at gen on a live node, and the
	// repo's write quorum (0 for the default).
	CurrentReplicas(ctx context.Context, repo transport.RepoID, gen transport.Generation, alive time.Duration) ([]transport.NodeID, int, error)
	// ClaimRestore leases the oldest pending restore (or one whose lease expired).
	ClaimRestore(ctx context.Context, now time.Time, lease time.Duration) (*RestoreJob, error)
	// FinishRestore marks job done at the generation it committed.
	FinishRestore(ctx context.Context, job *RestoreJob, gen transport.Generation) error
	// FailRestore marks job failed, or back to pending when retry.
	FailRestore(ctx context.Context, job *RestoreJob, retry bool, cause error) error
	// BeginRestoreTxn, MarkRestorePromoted and AbortRestoreTxn keep the txns row, as a router
	// does for a push.
	BeginRestoreTxn(ctx context.Context, job *RestoreJob, tx transport.TxID, base transport.Generation) error
	MarkRestorePromoted(ctx context.Context, tx transport.TxID, nodes []transport.NodeID) error
	AbortRestoreTxn(ctx context.Context, tx transport.TxID) error
	// CommitRestore applies changes with compare-and-swap, all or nothing, as a new
	// generation recorded under system:restore. ErrRefsMoved if any ref moved.
	CommitRestore(ctx context.Context, job *RestoreJob, tx transport.TxID, changes []RefChange) (transport.Generation, error)
	// DueRestoreTests returns the latest backup of up to n repos not verified in every, least
	// recently verified first, with their repo's object format.
	DueRestoreTests(ctx context.Context, now time.Time, every time.Duration, pct float64, minN int) ([]RestoreTest, error)
	// MarkVerified stamps verified_at on a backup.
	MarkVerified(ctx context.Context, b Backup, now time.Time) error
}

// RestoreTest is one backup to verify.
type RestoreTest struct {
	Backup
	ObjectFormat string
}

// ErrRefsMoved means a ref changed between the restore's plan and its commit.
var ErrRefsMoved = errors.New("refs moved during the restore")

// ErrNewerRefs means the restore would delete refs created after the backup and wasn't told
// to (--prune-newer-refs).
var ErrNewerRefs = errors.New("the restore would delete refs created after the backup")

const (
	restoreLease     = 2 * time.Hour
	restoreAttempts  = 3
	presignTTL       = time.Hour
	restoreTestEvery = 24 * time.Hour
	restoreTestPct   = 1.0
	restoreTestMin   = 20
)

// PlanRestore compares the refs at the backup with the current ones: the changes to make and
// the refs that exist now but not at the backup (deleted only with prune).
func PlanRestore(want, cur map[string]string, prune bool) (changes []RefChange, newer []string) {
	for _, name := range slices.Sorted(maps.Keys(want)) {
		if cur[name] != want[name] {
			changes = append(changes, RefChange{Name: name, Old: cur[name], New: want[name]})
		}
	}
	for _, name := range slices.Sorted(maps.Keys(cur)) {
		if _, ok := want[name]; !ok {
			newer = append(newer, name)
			if prune {
				changes = append(changes, RefChange{Name: name, Old: cur[name]})
			}
		}
	}
	return changes, newer
}

// Restores runs pending restores (M4.B2): one at a time, each a forward push of the backup's
// refs through the same steps as a router's push (design §9.2).
func (r *Reconciler) Restores(ctx context.Context) error {
	if r.cfg.OrgKEKs == nil || r.cfg.Objects == nil {
		return nil
	}
	for ctx.Err() == nil {
		job, err := r.cfg.Store.ClaimRestore(ctx, r.cfg.Clock.Now(), restoreLease)
		if err != nil || job == nil {
			return err
		}
		gen, err := r.restore(ctx, job)
		if err != nil {
			retry := job.Attempts < restoreAttempts && (errors.Is(err, ErrRefsMoved) || errors.Is(err, transport.ErrUnavailable) ||
				errors.Is(err, errNoQuorum))
			r.m.restores.WithLabelValues("error").Inc()
			r.cfg.Log.WarnContext(ctx, "restore failed", "job", job.ID, "repo", int64(job.Repo), "retry", retry, "err", err)
			if ferr := r.cfg.Store.FailRestore(ctx, job, retry, err); ferr != nil {
				return ferr
			}
			if retry {
				// The job is pending again and the oldest, so claiming now would take it straight
				// back and spend every attempt within milliseconds, before a lagging replica or
				// an unavailable node has had a chance to recover. The next pass retries it.
				return nil
			}
			continue
		}
		r.m.restores.WithLabelValues("ok").Inc()
		r.cfg.Log.InfoContext(ctx, "restore", "job", job.ID, "repo", int64(job.Repo), "backup_generation", int64(job.BackupGeneration),
			"generation", int64(gen))
		if err := r.cfg.Store.FinishRestore(ctx, job, gen); err != nil {
			return err
		}
	}
	return nil
}

// RebuildChanges adds to changes every ref of want they leave alone, as old = new: a rebuild's
// commit names every ref of the backup.
func RebuildChanges(want map[string]string, changes []RefChange) []RefChange {
	moved := make(map[string]bool, len(changes))
	for _, c := range changes {
		moved[c.Name] = true
	}
	for _, name := range slices.Sorted(maps.Keys(want)) {
		if !moved[name] {
			changes = append(changes, RefChange{Name: name, Old: want[name], New: want[name]})
		}
	}
	slices.SortFunc(changes, func(a, b RefChange) int { return strings.Compare(a.Name, b.Name) })
	return changes
}

var errNoQuorum = errors.New("fewer current replicas than the write quorum")

// chainBundles unwraps each link's DEK through the org's KEK (with the row's wrapping, which
// rotation keeps current) and presigns its URL.
func (r *Reconciler) chainBundles(ctx context.Context, org int64, chain []ChainLink) ([]transport.RestoreBundle, error) {
	ps, ok := r.cfg.Objects.(objstore.Presigner)
	if !ok {
		return nil, errors.New("the object store can't presign URLs")
	}
	kek, err := r.cfg.OrgKEKs.For(ctx, org, false)
	if err != nil {
		return nil, fmt.Errorf("org KEK: %w", err) // F32, or a destroyed KEK (crypto-shredded)
	}
	out := make([]transport.RestoreBundle, 0, len(chain))
	for _, l := range chain {
		aad := l.AAD()
		dek, err := keys.UnwrapDEK(ctx, kek, l.WrappedDEK, l.KEKVersion, aad)
		if err != nil {
			return nil, fmt.Errorf("unwrap the DEK of generation %d: %w", l.Generation, err)
		}
		u, err := ps.PresignGet(ctx, l.Key, presignTTL)
		if err != nil {
			return nil, err
		}
		out = append(out, transport.RestoreBundle{URL: u, DEK: dek, AAD: aad})
	}
	return out, nil
}

func (r *Reconciler) restore(ctx context.Context, job *RestoreJob) (transport.Generation, error) {
	chain, err := r.cfg.Store.Chain(ctx, job.Repo, job.BackupGeneration)
	if err != nil {
		return 0, err
	}
	if len(chain) == 0 || chain[len(chain)-1].Generation != job.BackupGeneration {
		return 0, fmt.Errorf("no backup chain ends at generation %d", job.BackupGeneration)
	}
	bundles, err := r.chainBundles(ctx, job.Org, chain)
	if err != nil {
		return 0, err
	}
	defer func() {
		for _, b := range bundles {
			clear(b.DEK)
		}
	}()
	want, err := r.cfg.Store.RefsAt(ctx, job.Repo, job.BackupGeneration)
	if err != nil {
		return 0, err
	}
	base, cur, err := r.cfg.Store.CurrentRefs(ctx, job.Repo)
	if err != nil {
		return 0, err
	}
	changes, newer := PlanRestore(want, cur, job.PruneNewerRefs)
	if len(newer) > 0 && !job.PruneNewerRefs {
		return 0, fmt.Errorf("%w: %s", ErrNewerRefs, strings.Join(newer, ", "))
	}
	replicasAt := base
	if job.Rebuild {
		// The replicas are empty whatever PostgreSQL says they applied. The commit names every
		// ref of the backup, the unchanged ones with old = new, so a rebuilt replica, whose refs
		// Promote set to the backup's, applies it as already there.
		changes = RebuildChanges(want, changes)
		replicasAt = -1
	} else if len(changes) == 0 {
		return base, nil // already at the backup's refs
	}
	nodes, q, err := r.cfg.Store.CurrentReplicas(ctx, job.Repo, replicasAt, r.cfg.HeartbeatTTL)
	if err != nil {
		return 0, err
	}
	q = max(q, r.cfg.Quorum, 1)
	if len(nodes) < q {
		return 0, fmt.Errorf("%w: %d of %d", errNoQuorum, len(nodes), q)
	}
	var tx transport.TxID
	_, _ = rand.Read(tx[:])
	tx[6], tx[8] = tx[6]&0x0f|0x40, tx[8]&0x3f|0x80 // a well-formed uuid for txns.id
	if err := r.cfg.Store.BeginRestoreTxn(ctx, job, tx, base); err != nil {
		return 0, err
	}
	committed := false
	var staged []transport.NodeID
	defer func() {
		if committed {
			return
		}
		actx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
		defer cancel()
		for _, id := range staged {
			if cl, err := r.cfg.Nodes.Get(id); err == nil {
				_ = cl.Abort(actx, job.Repo, tx)
			}
		}
		_ = r.cfg.Store.AbortRestoreTxn(actx, tx)
	}()

	// Stage the chain on every current replica; Q must take it, and every one must report
	// the refs ref_log says the repo had at the backup.
	wantRefs := make([]transport.BundleRef, 0, len(want))
	for _, name := range slices.Sorted(maps.Keys(want)) {
		wantRefs = append(wantRefs, transport.BundleRef{Name: name, Target: want[name]})
	}
	var (
		mu       sync.Mutex
		wg       sync.WaitGroup
		mismatch error
	)
	for _, id := range nodes {
		wg.Go(func() {
			cl, err := r.cfg.Nodes.Get(id)
			if err != nil {
				return
			}
			res, err := cl.Restore(ctx, transport.RestoreRequest{Repo: job.Repo, Tx: tx, ObjectFormat: job.ObjectFormat, Bundles: bundles,
				Rebuild: job.Rebuild})
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				r.cfg.Log.WarnContext(ctx, "restore: stage", "node", id, "err", err)
				if errors.Is(err, transport.ErrRejected) {
					mismatch = errors.Join(mismatch, err)
				}
				return
			}
			staged = append(staged, id)
			if !sameRefs(res.Refs, wantRefs) {
				mismatch = errors.Join(mismatch, fmt.Errorf("the backup's refs differ from ref_log at generation %d", job.BackupGeneration))
			}
		})
	}
	wg.Wait()
	if mismatch != nil {
		return 0, mismatch
	}
	if len(staged) < q {
		return 0, fmt.Errorf("%w: staged on %d of %d", errNoQuorum, len(staged), q)
	}
	promoted := r.fan(ctx, staged, func(ctx context.Context, cl transport.NodeClient) error { return cl.Promote(ctx, job.Repo, tx) })
	if len(promoted) < q {
		return 0, fmt.Errorf("%w: promoted on %d of %d", errNoQuorum, len(promoted), q)
	}
	if err := r.cfg.Store.MarkRestorePromoted(ctx, tx, promoted); err != nil {
		return 0, err
	}
	gen, err := r.cfg.Store.CommitRestore(ctx, job, tx, changes)
	if err != nil {
		return 0, err
	}
	committed = true
	r.fan(ctx, promoted, func(ctx context.Context, cl transport.NodeClient) error {
		_, err := cl.Apply(ctx, job.Repo, gen)
		return err
	}) // a replica that misses it is healed
	return gen, nil
}

// fan runs fn on each node at once and returns those where it succeeded.
func (r *Reconciler) fan(ctx context.Context, nodes []transport.NodeID, fn func(context.Context, transport.NodeClient) error) []transport.NodeID {
	var (
		mu sync.Mutex
		wg sync.WaitGroup
		ok []transport.NodeID
	)
	for _, id := range nodes {
		wg.Go(func() {
			cl, err := r.cfg.Nodes.Get(id)
			if err != nil {
				return
			}
			if err := fn(ctx, cl); err != nil {
				r.cfg.Log.WarnContext(ctx, "restore: node call", "node", id, "err", err)
				return
			}
			mu.Lock()
			ok = append(ok, id)
			mu.Unlock()
		})
	}
	wg.Wait()
	sort.Slice(ok, func(i, j int) bool { return ok[i] < ok[j] })
	return ok
}

func sameRefs(got, want []transport.BundleRef) bool {
	g := slices.Clone(got)
	slices.SortFunc(g, func(a, b transport.BundleRef) int { return strings.Compare(a.Name, b.Name) })
	return slices.Equal(g, want)
}

// RestoreTests verifies a sample of backups each day (design §9.2): a node downloads the
// chain into a scratch repo and runs fsck, and the refs must match ref_log at the backup's
// generation. A pass stamps verified_at; a failure is counted (the alert) and retried the
// next day.
func (r *Reconciler) RestoreTests(ctx context.Context) error {
	if r.cfg.OrgKEKs == nil || r.cfg.Objects == nil {
		return nil
	}
	due, err := r.cfg.Store.DueRestoreTests(ctx, r.cfg.Clock.Now(), restoreTestEvery, restoreTestPct, restoreTestMin)
	if err != nil {
		return err
	}
	for _, t := range due {
		if err := r.restoreTest(ctx, t); err != nil {
			r.m.restoreTests.WithLabelValues("failed").Inc()
			r.cfg.Log.ErrorContext(ctx, "restore test failed", "repo", int64(t.Repo), "generation", int64(t.Generation), "err", err)
			continue
		}
		r.m.restoreTests.WithLabelValues("ok").Inc()
		if err := r.cfg.Store.MarkVerified(ctx, t.Backup, r.cfg.Clock.Now()); err != nil {
			return err
		}
	}
	return nil
}

func (r *Reconciler) restoreTest(ctx context.Context, t RestoreTest) error {
	chain, err := r.cfg.Store.Chain(ctx, t.Repo, t.Generation)
	if err != nil {
		return err
	}
	if len(chain) == 0 || chain[len(chain)-1].Generation != t.Generation {
		return fmt.Errorf("no chain ends at generation %d", t.Generation)
	}
	bundles, err := r.chainBundles(ctx, t.Org, chain)
	if err != nil {
		return err
	}
	defer func() {
		for _, b := range bundles {
			clear(b.DEK)
		}
	}()
	want, err := r.cfg.Store.RefsAt(ctx, t.Repo, t.Generation)
	if err != nil {
		return err
	}
	nodes, _, err := r.cfg.Store.CurrentReplicas(ctx, t.Repo, -1, r.cfg.HeartbeatTTL)
	if err != nil {
		return err
	}
	if len(nodes) == 0 {
		return errors.New("no live replica to run the test on")
	}
	cl, err := r.cfg.Nodes.Get(nodes[0])
	if err != nil {
		return err
	}
	var tx transport.TxID
	_, _ = rand.Read(tx[:])
	res, err := cl.Restore(ctx, transport.RestoreRequest{Repo: t.Repo, Tx: tx, ObjectFormat: t.ObjectFormat, Bundles: bundles, Verify: true})
	if err != nil {
		return err
	}
	wantRefs := make([]transport.BundleRef, 0, len(want))
	for _, name := range slices.Sorted(maps.Keys(want)) {
		wantRefs = append(wantRefs, transport.BundleRef{Name: name, Target: want[name]})
	}
	if !sameRefs(res.Refs, wantRefs) {
		return fmt.Errorf("the backup's refs differ from ref_log at generation %d", t.Generation)
	}
	return nil
}
