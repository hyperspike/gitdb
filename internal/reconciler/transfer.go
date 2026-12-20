package reconciler

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/hyperspike/gitdb/internal/keys"
	"github.com/hyperspike/gitdb/internal/transport"
)

// Transfer is an accepted move of a repo between orgs (M5.M1), with the repo's backups rows.
type Transfer struct {
	Repo     transport.RepoID
	From, To int64
	ToPath   string
	Attempts int
	Backups  []Backup
}

// TransferStore is the transfer loop's view of PostgreSQL.
type TransferStore interface {
	// ExpireTransfers cancels the offers no one accepted by now, unfreezing their repos.
	ExpireTransfers(ctx context.Context, now time.Time) (int, error)
	// DueTransfers returns up to limit accepted transfers not waiting out a retry.
	DueTransfers(ctx context.Context, now time.Time, limit int) ([]Transfer, error)
	// FinishTransfer moves the repo in one transaction, giving its backups rows the wrappings
	// in rewrapped (one per row of t.Backups, under the receiving org's KEK). It returns
	// ErrTransferRaced when the repo's backups rows are no longer t.Backups.
	FinishTransfer(ctx context.Context, t Transfer, rewrapped []Backup) error
	// FailTransfer records cause and the retry time.
	FailTransfer(ctx context.Context, repo transport.RepoID, retry time.Time, cause error) error
}

// ErrTransferRaced means a backup of the repo was added or dropped between reading its rows and
// moving it; the next pass re-wraps again.
var ErrTransferRaced = errors.New("the repo's backups changed during the transfer")

// ErrTransferCancelled means an org of the transfer is being erased: the transfer was dropped
// and the repo unfrozen.
var ErrTransferCancelled = errors.New("an org of the transfer is being erased: the transfer was cancelled")

// Transfers finishes accepted transfers: each backups row's DEK is unwrapped with the old org's
// KEK and wrapped with the receiving org's, and the repo then moves with every row it owns.
// The bundles' streams stay bound to the org they were written under (the row records it), so
// nothing is re-uploaded. Offers left unaccepted past their expiry are cancelled first.
func (r *Reconciler) Transfers(ctx context.Context) error {
	now := r.cfg.Clock.Now()
	if n, err := r.cfg.Store.ExpireTransfers(ctx, now); err != nil {
		return err
	} else if n > 0 {
		r.cfg.Log.InfoContext(ctx, "transfer offers expired", "count", n)
	}
	due, err := r.cfg.Store.DueTransfers(ctx, now, 20)
	if err != nil {
		return err
	}
	var errs []error
	for _, t := range due {
		err := r.transfer(ctx, t)
		if errors.Is(err, ErrTransferCancelled) {
			r.m.transfers.WithLabelValues("cancelled").Inc()
			r.cfg.Log.WarnContext(ctx, "repo transfer cancelled", "repo", int64(t.Repo), "err", err)
			continue
		}
		if err == nil {
			r.m.transfers.WithLabelValues("ok").Inc()
			r.cfg.Log.InfoContext(ctx, "repo transferred", "repo", int64(t.Repo), "from_org", t.From, "to_org", t.To)
			continue
		}
		r.m.transfers.WithLabelValues("error").Inc()
		retry := now.Add(min(time.Duration(1<<min(t.Attempts, 10))*time.Second, 10*time.Minute))
		if errors.Is(err, ErrTransferRaced) {
			retry = now
		}
		r.cfg.Log.WarnContext(ctx, "repo transfer failed", "repo", int64(t.Repo), "err", err)
		errs = append(errs, errors.Join(err, r.cfg.Store.FailTransfer(ctx, t.Repo, retry, err)))
	}
	return errors.Join(errs...)
}

func (r *Reconciler) transfer(ctx context.Context, t Transfer) error {
	var out []Backup
	if len(t.Backups) > 0 {
		if r.cfg.OrgKEKs == nil {
			return errors.New("the repo has backups and no KEK store is configured")
		}
		from, err := r.cfg.OrgKEKs.For(ctx, t.From, false)
		if err != nil {
			return fmt.Errorf("the old org's KEK: %w", err)
		}
		to, err := r.cfg.OrgKEKs.For(ctx, t.To, true)
		if err != nil {
			return fmt.Errorf("the receiving org's KEK: %w", err)
		}
		if err := r.cfg.Store.RecordOrgKEK(ctx, t.To, to.Ref(), r.cfg.Clock.Now()); err != nil {
			return err
		}
		for _, b := range t.Backups {
			wrapped, v, err := keys.RewrapTo(ctx, from, to, b.WrappedDEK, b.KEKVersion, b.AAD())
			if err != nil {
				return fmt.Errorf("rewrap generation %d (%s): %w", b.Generation, b.Kind, err)
			}
			nb := b
			nb.Org, nb.WrappedDEK, nb.KEKVersion = t.To, wrapped, v
			if nb.AADOrg == 0 {
				nb.AADOrg = b.Org
			}
			out = append(out, nb)
		}
	}
	return r.cfg.Store.FinishTransfer(ctx, t, out)
}
