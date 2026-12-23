package reconciler

import (
	"context"
	"fmt"
	"time"

	"github.com/hyperspike/gitdb/internal/transport"
)

// ScanJob is one row of secret_scan_queue with the replicas that can serve it.
type ScanJob struct {
	ID         int64
	Org        int64
	Repo       transport.RepoID
	Generation transport.Generation
	Tips       [][]byte
	Exclude    [][]byte
	Full       bool
	Import     bool // an import's history, which no push scanned
	Attempts   int
	// Replicas have applied Generation and sit on live nodes, best first.
	Replicas []transport.NodeID
}

// ScanStore is the rescan loop's part of Store.
type ScanStore interface {
	// QueueBaselines queues a full scan for up to limit repos not yet baselined with
	// rulesVersion and records them as baselined, returning how many it queued.
	QueueBaselines(ctx context.Context, rulesVersion string, limit int) (int, error)
	// PendingScans returns up to limit jobs due now: imports', or the rest.
	PendingScans(ctx context.Context, imports bool, alive time.Duration, limit int) ([]ScanJob, error)
	// FinishScan records a job's findings as open (skipping ones already recorded), revokes a
	// live GitDB token found in a public repo, and marks the job done. It returns how many
	// findings were new and how many credentials it revoked.
	FinishScan(ctx context.Context, job ScanJob, findings []transport.SecretFinding) (added, revoked int, err error)
	// FailScan schedules a job's retry after backoff.
	FailScan(ctx context.Context, job ScanJob, backoff time.Duration, cause error) error
}

// Rescan works the secret-scan queue (design §11.9): pushes whose scan was skipped, and
// baselines when the rule set changes.
func (r *Reconciler) Rescan(ctx context.Context) error {
	if r.cfg.RulesVersion != "" {
		n, err := r.cfg.Store.QueueBaselines(ctx, r.cfg.RulesVersion, 100)
		if err != nil {
			return fmt.Errorf("queue baselines: %w", err)
		}
		if n > 0 {
			r.cfg.Log.InfoContext(ctx, "secret scan baselines queued", "repos", n, "rules", r.cfg.RulesVersion)
		}
	}
	jobs, err := r.cfg.Store.PendingScans(ctx, false, r.cfg.HeartbeatTTL, 20)
	if err != nil {
		return fmt.Errorf("pending scans: %w", err)
	}
	var firstErr error
	for _, j := range jobs {
		if err := r.rescan(ctx, j, r.cfg.HealTimeout); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// importScans is how many imports are scanned at once.
const importScans = 4

// ScanImports scans the history that imports brought (FetchMirror's import_history). It is a
// loop of its own, since one import can take hours and pushes' rescans mustn't wait for it. As
// long as anything runs it keeps looking for more, so a small import doesn't wait for a large
// one either.
func (r *Reconciler) ScanImports(ctx context.Context) error {
	running := map[int64]bool{}
	type outcome struct {
		job int64
		err error
	}
	done := make(chan outcome)
	poll := r.cfg.Clock.NewTicker(r.rescanInterval())
	defer poll.Stop()
	var firstErr error
	for {
		if firstErr == nil && ctx.Err() == nil && len(running) < importScans {
			jobs, err := r.cfg.Store.PendingScans(ctx, true, r.cfg.HeartbeatTTL, 2*importScans)
			if err != nil {
				firstErr = fmt.Errorf("pending import scans: %w", err)
			}
			for _, j := range jobs {
				if running[j.ID] || len(running) == importScans {
					continue
				}
				running[j.ID] = true
				go func() { done <- outcome{j.ID, r.rescan(ctx, j, r.cfg.ImportScanTimeout)} }()
			}
		}
		if len(running) == 0 {
			return firstErr
		}
		select {
		case o := <-done:
			delete(running, o.job)
			if firstErr == nil {
				firstErr = o.err
			}
		case <-poll.Chan():
		}
	}
}

func (r *Reconciler) rescanInterval() time.Duration {
	if r.cfg.RescanInterval > 0 {
		return r.cfg.RescanInterval
	}
	return 30 * time.Second
}

func (r *Reconciler) rescan(ctx context.Context, j ScanJob, timeout time.Duration) error {
	fail := func(cause error) error {
		backoff := min(time.Minute<<min(j.Attempts, 6), time.Hour)
		r.m.rescans.WithLabelValues("error").Inc()
		if err := r.cfg.Store.FailScan(ctx, j, backoff, cause); err != nil {
			return err
		}
		r.cfg.Log.WarnContext(ctx, "secret rescan failed", "job", j.ID, "repo", j.Repo, "err", cause)
		return nil
	}
	if len(j.Replicas) == 0 {
		return fail(fmt.Errorf("no live replica at generation %d", j.Generation))
	}
	var res transport.ScanResult
	var err error
	for _, id := range j.Replicas {
		var cl transport.NodeClient
		if cl, err = r.cfg.Nodes.Get(id); err != nil {
			continue
		}
		sctx, cancel := context.WithTimeout(ctx, timeout)
		res, err = cl.ScanRepo(sctx, transport.ScanRequest{Repo: j.Repo, Generation: j.Generation, Tips: j.Tips, Exclude: j.Exclude, Full: j.Full})
		cancel()
		if err == nil {
			break
		}
	}
	if err != nil {
		return fail(err)
	}
	added, revoked, err := r.cfg.Store.FinishScan(ctx, j, res.Findings)
	if err != nil {
		return err
	}
	r.m.rescans.WithLabelValues("ok").Inc()
	r.m.findings.Add(float64(added))
	r.m.revoked.Add(float64(revoked))
	r.cfg.Log.InfoContext(ctx, "secret rescan", "job", j.ID, "repo", j.Repo, "blobs", res.Scanned, "new_findings", added, "revoked", revoked)
	return nil
}
