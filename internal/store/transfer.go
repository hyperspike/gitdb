package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/hyperspike/gitdb/internal/reconciler"
	"github.com/hyperspike/gitdb/internal/transport"
)

// ExpireTransfers implements reconciler.TransferStore: each unaccepted offer past its expiry
// is deleted and its repo's read_only restored, in one statement per offer.
func (s ReconcilerStore) ExpireTransfers(ctx context.Context, now time.Time) (int, error) {
	n := 0
	for {
		var repo int64
		err := pgx.BeginTxFunc(ctx, s.Pool, pgx.TxOptions{}, func(tx pgx.Tx) error {
			var from, by int64
			var wasRO bool
			err := tx.QueryRow(ctx, `DELETE FROM repo_transfers WHERE repo_id = (
				  SELECT repo_id FROM repo_transfers WHERE accepted_at IS NULL AND expires_at <= $1
				   ORDER BY expires_at LIMIT 1 FOR UPDATE SKIP LOCKED)
				RETURNING repo_id, from_org_id, offered_by, was_read_only`, now).Scan(&repo, &from, &by, &wasRO)
			if err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `UPDATE repos SET read_only = $2 WHERE id = $1`, repo, wasRO); err != nil {
				return err
			}
			_, err = tx.Exec(ctx, `INSERT INTO audit_log (org_id, actor_id, action, target)
				VALUES ($1, $2, 'repo.transfer.expire', jsonb_build_object('repo', $3::bigint))`, from, by, repo)
			return err
		})
		if errors.Is(err, pgx.ErrNoRows) {
			return n, nil
		}
		if err != nil {
			return n, err
		}
		n++
	}
}

// DueTransfers implements reconciler.TransferStore.
func (s ReconcilerStore) DueTransfers(ctx context.Context, now time.Time, limit int) ([]reconciler.Transfer, error) {
	rows, err := s.Pool.Query(ctx, `SELECT repo_id, from_org_id, to_org_id, to_path, attempts FROM repo_transfers
		WHERE accepted_at IS NOT NULL AND retry_at <= $1 ORDER BY accepted_at, repo_id LIMIT $2`, now, limit)
	if err != nil {
		return nil, err
	}
	ts, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (reconciler.Transfer, error) {
		var (
			t        reconciler.Transfer
			repo     int64
			attempts int32
		)
		err := r.Scan(&repo, &t.From, &t.To, &t.ToPath, &attempts)
		t.Repo, t.Attempts = transport.RepoID(repo), int(attempts)
		return t, err
	})
	if err != nil {
		return nil, err
	}
	for i := range ts {
		if ts[i].Backups, err = s.repoBackups(ctx, ts[i].Repo); err != nil {
			return nil, err
		}
	}
	return ts, nil
}

func (s ReconcilerStore) repoBackups(ctx context.Context, repo transport.RepoID) ([]reconciler.Backup, error) {
	rows, err := s.Pool.Query(ctx, `SELECT org_id, generation, kind, wrapped_dek, kek_version, coalesce(aad_org_id, 0)
		FROM backups WHERE repo_id = $1 ORDER BY generation, kind`, int64(repo))
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (reconciler.Backup, error) {
		var (
			b   reconciler.Backup
			gen int64
			ver int32
		)
		err := r.Scan(&b.Org, &gen, &b.Kind, &b.WrappedDEK, &ver, &b.AADOrg)
		b.Repo, b.Generation, b.KEKVersion = repo, transport.Generation(gen), int(ver)
		return b, err
	})
}

var levelRank = map[string]int{"standard": 0, "restricted": 1, "regulated": 2}

// FinishTransfer implements reconciler.TransferStore. The repo row's org change cascades to
// every row fenced by (repo_id, org_id); what the old org owned that names the repo (its
// redirects, the grants on the repo) is deleted. The repo ends at least at the receiving
// org's default protection level, as a fork into it would.
func (s ReconcilerStore) FinishTransfer(ctx context.Context, t reconciler.Transfer, rewrapped []reconciler.Backup) error {
	cancelled := false
	err := pgx.BeginTxFunc(ctx, s.Pool, pgx.TxOptions{}, func(tx pgx.Tx) error {
		var (
			from, to, offeredBy, acceptedBy int64
			toPath                          string
			wasRO                           bool
		)
		err := tx.QueryRow(ctx, `SELECT from_org_id, to_org_id, to_path, was_read_only, offered_by, accepted_by
			FROM repo_transfers WHERE repo_id = $1 AND accepted_at IS NOT NULL FOR UPDATE`, int64(t.Repo)).
			Scan(&from, &to, &toPath, &wasRO, &offeredBy, &acceptedBy)
		if err != nil {
			return fmt.Errorf("transfer of repo %d: %w", t.Repo, err)
		}
		// An org erased since the acceptance takes part in no transfer: unfreeze the repo.
		var erasing bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM org_erasures WHERE org_id IN ($1, $2))`, from, to).
			Scan(&erasing); err != nil {
			return err
		}
		if erasing {
			for _, q := range []string{`DELETE FROM repo_transfers WHERE repo_id = $1`, `UPDATE repos SET read_only = $2 WHERE id = $1`} {
				args := []any{int64(t.Repo)}
				if strings.Contains(q, "$2") {
					args = append(args, wasRO)
				}
				if _, err := tx.Exec(ctx, q, args...); err != nil {
					return err
				}
			}
			cancelled = true
			return nil // committed: the cancellation stands
		}
		var (
			oldPath, level, toLevel string
			public                  bool
		)
		if err := tx.QueryRow(ctx, `SELECT r.path, r.protection_level, r.public_read, o.default_protection_level
			FROM repos r, orgs o WHERE r.id = $1 AND r.org_id = $2 AND o.id = $3 FOR UPDATE OF r`, int64(t.Repo), from, to).
			Scan(&oldPath, &level, &public, &toLevel); err != nil {
			return fmt.Errorf("repo %d in org %d: %w", t.Repo, from, err)
		}
		// The rows as re-wrapped, no more and no fewer.
		cur, err := tx.Query(ctx, `SELECT generation, kind FROM backups WHERE repo_id = $1 FOR UPDATE`, int64(t.Repo))
		if err != nil {
			return err
		}
		have, err := pgx.CollectRows(cur, func(r pgx.CollectableRow) (string, error) {
			var (
				g    int64
				kind string
			)
			err := r.Scan(&g, &kind)
			return fmt.Sprintf("%d/%s", g, kind), err
		})
		if err != nil {
			return err
		}
		want := map[string]bool{}
		for _, b := range rewrapped {
			want[fmt.Sprintf("%d/%s", b.Generation, b.Kind)] = true
		}
		if len(have) != len(want) {
			return reconciler.ErrTransferRaced
		}
		for _, k := range have {
			if !want[k] {
				return reconciler.ErrTransferRaced
			}
		}
		for _, b := range rewrapped {
			if _, err := tx.Exec(ctx, `UPDATE backups SET wrapped_dek = $4, kek_version = $5, aad_org_id = $6
				WHERE repo_id = $1 AND generation = $2 AND kind = $3`,
				int64(t.Repo), int64(b.Generation), b.Kind, b.WrappedDEK, b.KEKVersion, b.AADOrg); err != nil {
				return err
			}
		}
		for _, q := range []string{
			`DELETE FROM repo_redirects WHERE repo_id = $1`,
			`DELETE FROM grants WHERE repo_id = $1`,
			`DELETE FROM repo_transfers WHERE repo_id = $1`, // unfreezes the repo
		} {
			if _, err := tx.Exec(ctx, q, int64(t.Repo)); err != nil {
				return err
			}
		}
		if levelRank[toLevel] > levelRank[level] {
			level, public = toLevel, false
		}
		// The path trigger (0029) drops a redirect the new path held, in the new org.
		if _, err := tx.Exec(ctx, `SELECT set_config('gitdb.org_id', $1::bigint::text, true)`, to); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE repos SET org_id = $2, path = $3, read_only = $4, protection_level = $5, public_read = $6
			WHERE id = $1`, int64(t.Repo), to, toPath, wasRO, level, public); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE secret_scan_baselines SET org_id = $2 WHERE repo_id = $1`, int64(t.Repo), to); err != nil {
			return err
		}
		target := map[string]any{"repo": int64(t.Repo), "from_org": from, "to_org": to, "from_path": oldPath, "to_path": toPath,
			"backups_rewrapped": len(rewrapped)}
		for _, a := range []struct{ org, actor int64 }{{from, offeredBy}, {to, acceptedBy}} {
			if _, err := tx.Exec(ctx, `INSERT INTO audit_log (org_id, actor_id, action, target) VALUES ($1, $2, 'repo.transfer.finish', $3)`,
				a.org, a.actor, target); err != nil {
				return err
			}
		}
		return nil
	})
	if err == nil && cancelled {
		return reconciler.ErrTransferCancelled
	}
	return err
}

// FailTransfer implements reconciler.TransferStore.
func (s ReconcilerStore) FailTransfer(ctx context.Context, repo transport.RepoID, retry time.Time, cause error) error {
	_, err := s.Pool.Exec(ctx, `UPDATE repo_transfers SET attempts = attempts + 1, retry_at = $2, last_error = $3 WHERE repo_id = $1`,
		int64(repo), retry, cause.Error())
	return err
}
