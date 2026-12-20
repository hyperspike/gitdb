package reconciler

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/hyperspike/gitdb/internal/keys"
	"github.com/hyperspike/gitdb/internal/objstore"
	"github.com/hyperspike/gitdb/internal/transport"
)

// BackupJob is one repo's next backup bundle (design §9.2).
type BackupJob struct {
	Repo         transport.RepoID
	Org          int64
	ObjectFormat string
	Generation   transport.Generation
	Kind         string // "full" or "incremental"
	// Base and BaseTips are the previous backup's, for an incremental.
	Base     transport.Generation
	BaseTips []string
	// Node holds a current replica on a live node.
	Node     transport.NodeID
	Failures int
}

// Backup is a backups row.
type Backup struct {
	Repo       transport.RepoID
	Org        int64 // the owner, whose KEK wraps the DEK
	Generation transport.Generation
	Kind       string
	WrappedDEK []byte
	KEKVersion int
	// AADOrg is the org the bundle was written under, when the repo has moved since (M5.M1);
	// 0 means Org. The bundle's stream is bound to it.
	AADOrg int64
}

// AAD is the bundle's associated data: its DEK's wrapping and its stream are bound to it.
func (b Backup) AAD() []byte {
	org := b.Org
	if b.AADOrg != 0 {
		org = b.AADOrg
	}
	return keys.BundleAAD(org, int64(b.Repo), int64(b.Generation), b.Kind)
}

// BackupStatus is what the RPO metrics read.
type BackupStatus struct {
	// OldestUnbacked is the age of the oldest change not in any backup, over all repos.
	OldestUnbacked time.Duration
	// Overdue counts repos with a change older than twice backup_interval not backed up.
	Overdue int
}

// BackupStore is the backup loops' part of Store.
type BackupStore interface {
	// ClaimBackups leases up to limit repos due a backup: changed since their last backup,
	// which is older than every (or never made), or ending in incrementals on a full older
	// than full (a consolidating full, so retention can expire the old chain), with a current replica on a live node, not
	// leased in the last lease, and past their retry time. The kind is full when the repo has
	// no full bundle, the last is older than full, or chain incrementals follow it.
	ClaimBackups(ctx context.Context, now time.Time, every, full time.Duration, chain int, lease, alive time.Duration, limit int) ([]BackupJob, error)
	// FinishBackup inserts the backups row (only now that the upload succeeded) and releases
	// the lease.
	FinishBackup(ctx context.Context, job BackupJob, res transport.BackupResult, h *keys.Header, now time.Time) error
	// FailBackup releases the lease with a retry time; count adds a failure.
	FailBackup(ctx context.Context, job BackupJob, retry time.Time, count bool, cause error) error
	// RecordOrgKEK notes that org's KEK exists, the first time.
	RecordOrgKEK(ctx context.Context, org int64, ref string, now time.Time) error
	// DueKEKRotations returns orgs whose KEK was last rotated before now-every.
	DueKEKRotations(ctx context.Context, now time.Time, every time.Duration) ([]int64, error)
	// OrgBackups returns org's backups rows wrapped under a version older than version.
	OrgBackups(ctx context.Context, org int64, version int) ([]Backup, error)
	// Rewrapped stores a backups row's new wrapping.
	Rewrapped(ctx context.Context, b Backup, wrapped []byte, version int) error
	// FinishKEKRotation records org's rotation at now.
	FinishKEKRotation(ctx context.Context, org int64, now time.Time) error
	// BackupStatus reads the RPO numbers at now.
	BackupStatus(ctx context.Context, now time.Time, every time.Duration) (BackupStatus, error)
	// ExpiredBackups returns up to limit bundles no restore point after cutoff needs.
	ExpiredBackups(ctx context.Context, cutoff time.Time, limit int) ([]ExpiredBackup, error)
	// DropBackup deletes an expired bundle's row.
	DropBackup(ctx context.Context, b ExpiredBackup) error
	// ClaimSweeps leases up to limit repos marked for a sweep of orphaned backup objects
	// (F17), with the keys their backups rows name; FinishSweep releases one.
	ClaimSweeps(ctx context.Context, now time.Time, lease time.Duration, limit int) ([]Sweep, error)
	FinishSweep(ctx context.Context, repo transport.RepoID, done bool) error
}

// Sweep is a repo whose backup prefix may hold objects of a backup that died: Keep are the
// bundle keys its rows name.
type Sweep struct {
	Repo transport.RepoID
	Keep []string
}

// ExpiredBackup is a bundle past retention.
type ExpiredBackup struct {
	Repo       transport.RepoID
	Generation transport.Generation
	Kind       string
	Key        string
}

const (
	defaultBackupEvery   = time.Hour
	defaultBackupFull    = 7 * 24 * time.Hour
	defaultBackupChain   = 24
	defaultBackupTimeout = 2 * time.Hour
	backupBatch          = 4
)

// Backups bundles the repos that are due (M4.B1): for each, seal a fresh DEK under the
// org's KEK (made on the org's first backup) and have a current replica write the encrypted
// bundle and its manifest; the backups row is inserted once the upload has succeeded. A
// replica that has moved past the claimed generation is retried at once with the new one.
func (r *Reconciler) Backups(ctx context.Context) error {
	if r.cfg.OrgKEKs == nil {
		return nil
	}
	every, full, timeout := r.cfg.BackupInterval, r.cfg.BackupFullInterval, r.cfg.BackupTimeout
	if every <= 0 {
		every = defaultBackupEvery
	}
	if full <= 0 {
		full = defaultBackupFull
	}
	if timeout <= 0 {
		timeout = defaultBackupTimeout
	}
	defer r.backupStatus(ctx, every)
	if r.cfg.Objects != nil {
		if err := r.sweepBackups(ctx, timeout); err != nil {
			r.cfg.Log.WarnContext(ctx, "backup sweep", "err", err)
		}
	}
	// Batches of backupBatch until nothing is due: a pass drains the queue, so the rate is
	// bounded by bundle time, not by the loop interval.
	var errs error
	for ctx.Err() == nil {
		jobs, err := r.cfg.Store.ClaimBackups(ctx, r.cfg.Clock.Now(), every, full, defaultBackupChain, timeout, r.cfg.HeartbeatTTL, backupBatch)
		if err != nil {
			return errors.Join(errs, fmt.Errorf("claim backups: %w", err))
		}
		if len(jobs) == 0 {
			break
		}
		var (
			wg sync.WaitGroup
			mu sync.Mutex
		)
		for _, j := range jobs {
			wg.Go(func() {
				if err := r.backup(ctx, j, timeout); err != nil {
					mu.Lock()
					errs = errors.Join(errs, err)
					mu.Unlock()
				}
			})
		}
		wg.Wait()
	}
	return errs
}

func (r *Reconciler) backup(ctx context.Context, j BackupJob, timeout time.Duration) error {
	res, h, err := r.runBackup(ctx, j, timeout)
	now := r.cfg.Clock.Now()
	if err != nil {
		r.m.backups.WithLabelValues(j.Kind, "error").Inc()
		// A replica that has moved on: try again shortly, no failure counted.
		if errors.Is(err, transport.ErrConflict) {
			return r.cfg.Store.FailBackup(ctx, j, now.Add(time.Second), false, err)
		}
		backoff := min(time.Minute<<min(j.Failures, 6), time.Hour)
		r.cfg.Log.WarnContext(ctx, "backup failed", "repo", int64(j.Repo), "node", j.Node, "kind", j.Kind,
			"failures", j.Failures+1, "retry_in", backoff, "err", err)
		return r.cfg.Store.FailBackup(ctx, j, now.Add(backoff), true, err)
	}
	r.m.backups.WithLabelValues(j.Kind, "ok").Inc()
	r.m.backupBytes.Add(float64(res.Bytes))
	r.cfg.Log.InfoContext(ctx, "backup", "repo", int64(j.Repo), "generation", int64(j.Generation), "kind", j.Kind,
		"bytes", res.Bytes, "node", j.Node)
	return r.cfg.Store.FinishBackup(ctx, j, res, h, now)
}

func (r *Reconciler) runBackup(ctx context.Context, j BackupJob, timeout time.Duration) (transport.BackupResult, *keys.Header, error) {
	kek, err := r.cfg.OrgKEKs.For(ctx, j.Org, true)
	if err != nil {
		return transport.BackupResult{}, nil, fmt.Errorf("org KEK: %w", err) // F32: the KEK store is down; the hot path isn't touched
	}
	if err := r.cfg.Store.RecordOrgKEK(ctx, j.Org, kek.Ref(), r.cfg.Clock.Now()); err != nil {
		return transport.BackupResult{}, nil, err
	}
	dek, header, h, err := keys.Seal(ctx, kek, keys.BundleAAD(j.Org, int64(j.Repo), int64(j.Generation), j.Kind))
	if err != nil {
		return transport.BackupResult{}, nil, err
	}
	cl, err := r.cfg.Nodes.Get(j.Node)
	if err != nil {
		return transport.BackupResult{}, nil, err
	}
	bctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	res, err := cl.Backup(bctx, transport.BackupRequest{Repo: j.Repo, Org: j.Org, ObjectFormat: j.ObjectFormat,
		Generation: j.Generation, Kind: j.Kind, Base: j.Base, Exclude: j.BaseTips, DEK: dek, Header: header})
	clear(dek)
	return res, h, err
}

func (r *Reconciler) backupStatus(ctx context.Context, every time.Duration) {
	st, err := r.cfg.Store.BackupStatus(ctx, r.cfg.Clock.Now(), every)
	if err != nil {
		r.cfg.Log.WarnContext(ctx, "backup status", "err", err)
		return
	}
	r.m.backupAge.Set(st.OldestUnbacked.Seconds())
	r.m.backupOverdue.Set(float64(st.Overdue))
}

// RotateKEKs rotates each org's KEK every kek_rotation and re-wraps its backups rows under
// the new version (design §11.8). The bundles' own headers keep the old wrapping, which stays
// valid until they expire: kek_rotation is longer than backup retention.
func (r *Reconciler) RotateKEKs(ctx context.Context) error {
	if r.cfg.OrgKEKs == nil || r.cfg.KEKRotation <= 0 {
		return nil
	}
	orgs, err := r.cfg.Store.DueKEKRotations(ctx, r.cfg.Clock.Now(), r.cfg.KEKRotation)
	if err != nil {
		return err
	}
	for _, org := range orgs {
		if err := r.rotateKEK(ctx, org); err != nil {
			r.cfg.Log.WarnContext(ctx, "KEK rotation failed", "org", org, "err", err)
			continue
		}
		r.m.kekRotations.Inc()
	}
	return nil
}

func (r *Reconciler) rotateKEK(ctx context.Context, org int64) error {
	if err := r.cfg.OrgKEKs.Rotate(ctx, org); err != nil {
		return err
	}
	kek, err := r.cfg.OrgKEKs.For(ctx, org, false)
	if err != nil {
		return err
	}
	// The current version: wrap something and see.
	_, current, err := kek.Wrap(ctx, make([]byte, 32), []byte("gitdb-kek-version-probe"))
	if err != nil {
		return err
	}
	rows, err := r.cfg.Store.OrgBackups(ctx, org, current)
	if err != nil {
		return err
	}
	for _, b := range rows {
		wrapped, v, err := keys.Rewrap(ctx, kek, b.WrappedDEK, b.KEKVersion, b.AAD())
		if err != nil {
			return fmt.Errorf("rewrap repo %d generation %d: %w", b.Repo, b.Generation, err)
		}
		if err := r.cfg.Store.Rewrapped(ctx, b, wrapped, v); err != nil {
			return err
		}
	}
	return r.cfg.Store.FinishKEKRotation(ctx, org, r.cfg.Clock.Now())
}

// sweepBackups deletes, under the backup lease, the objects of backups that died (F17): every
// key under a marked repo's backups prefix that no backups row names, bundle or manifest.
// Readers only follow rows, so until then the orphans are ignored.
func (r *Reconciler) sweepBackups(ctx context.Context, lease time.Duration) error {
	sweeps, err := r.cfg.Store.ClaimSweeps(ctx, r.cfg.Clock.Now(), lease, 50)
	if err != nil {
		return err
	}
	var errs []error
	for _, w := range sweeps {
		err := r.sweep(ctx, w)
		if err != nil {
			errs = append(errs, fmt.Errorf("repo %d: %w", w.Repo, err))
		}
		if ferr := r.cfg.Store.FinishSweep(ctx, w.Repo, err == nil); ferr != nil {
			errs = append(errs, ferr)
		}
	}
	return errors.Join(errs...)
}

func (r *Reconciler) sweep(ctx context.Context, w Sweep) error {
	keep := make(map[string]bool, len(w.Keep))
	for _, k := range w.Keep {
		keep[k] = true
	}
	objs, err := r.cfg.Objects.List(ctx, fmt.Sprintf("repos/%d/backups/", w.Repo))
	if err != nil {
		return err
	}
	for _, k := range objs {
		if keep[strings.TrimSuffix(k, ".manifest.json")] {
			continue
		}
		if err := r.cfg.Objects.Delete(ctx, k); err != nil && !errors.Is(err, objstore.ErrNotFound) {
			return err
		}
		r.m.swept.Inc()
		r.cfg.Log.InfoContext(ctx, "orphaned backup object deleted", "repo", int64(w.Repo), "key", k)
	}
	return nil
}
