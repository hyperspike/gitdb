package store

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/hyperspike/gitdb/internal/auth"
	"github.com/hyperspike/gitdb/internal/failpoint"
	"github.com/hyperspike/gitdb/internal/reflog"
	"github.com/hyperspike/gitdb/internal/router"
	"github.com/hyperspike/gitdb/internal/store/db"
	"github.com/hyperspike/gitdb/internal/transport"
)

// RouterStore is router.Store over PostgreSQL, run as gitdb_router.
type RouterStore struct{ Pool *pgxpool.Pool }

var _ router.Store = RouterStore{}

func uuidString(tx transport.TxID) string {
	h := tx.String()
	return h[:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:]
}

// ResolveRepo implements router.Store: the org by name (orgs is unfenced), then the repo
// under that org's context (design §11.7).
func (s RouterStore) ResolveRepo(ctx context.Context, path string) (router.Repo, error) {
	org, _, ok := cutOrg(path)
	if !ok {
		return router.Repo{}, router.ErrNotFound
	}
	orgID, err := db.New(s.Pool).GetOrgByName(ctx, org)
	if errors.Is(err, pgx.ErrNoRows) {
		return router.Repo{}, router.ErrNotFound
	}
	if err != nil {
		return router.Repo{}, err
	}
	var r db.GetRepoByPathRow
	err = SecureTx(ctx, s.Pool, orgID, func(tx pgx.Tx) error {
		var err error
		r, err = db.New(tx).GetRepoByPath(ctx, path)
		if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		// A renamed repo's old path redirects to it for a grace period (M5.M1).
		var cur string
		if err := tx.QueryRow(ctx, `SELECT r.path FROM repo_redirects d JOIN repos r ON r.id = d.repo_id
			WHERE d.path = $1 AND d.expires_at > now() AND r.deleted_at IS NULL`, path).Scan(&cur); err != nil {
			return err
		}
		r, err = db.New(tx).GetRepoByPath(ctx, cur)
		return err
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return router.Repo{}, router.ErrNotFound
	}
	if err != nil {
		return router.Repo{}, err
	}
	return router.Repo{
		ID: transport.RepoID(r.ID), Org: r.OrgID, Path: r.Path, ObjectFormat: r.ObjectFormat,
		Generation: transport.Generation(r.Generation), Head: r.Head, ReadOnly: r.ReadOnly,
		PublicRead: r.PublicRead, Tier: r.Tier, ProtectionLevel: r.ProtectionLevel, WriteQuorum: int(deref(r.WriteQuorum)),
		Pool: deref(r.PoolID), SigningMode: r.SigningMode, SigningFormat: r.SigningFormat,
	}, nil
}

// ResolveRepoByID implements router.Store: the repo's org through gitdb.repo_org (migration
// 0025), then the repo under that org's context.
func (s RouterStore) ResolveRepoByID(ctx context.Context, id transport.RepoID) (router.Repo, error) {
	orgID, err := db.New(s.Pool).RepoOrg(ctx, int64(id))
	if err != nil {
		return router.Repo{}, err
	}
	if orgID == 0 {
		return router.Repo{}, router.ErrNotFound
	}
	var r db.GetRepoByIDRow
	err = SecureTx(ctx, s.Pool, orgID, func(tx pgx.Tx) error {
		var err error
		r, err = db.New(tx).GetRepoByID(ctx, int64(id))
		return err
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return router.Repo{}, router.ErrNotFound
	}
	if err != nil {
		return router.Repo{}, err
	}
	return router.Repo{
		ID: transport.RepoID(r.ID), Org: r.OrgID, Path: r.Path, ObjectFormat: r.ObjectFormat,
		Generation: transport.Generation(r.Generation), Head: r.Head, ReadOnly: r.ReadOnly,
		PublicRead: r.PublicRead, Tier: r.Tier, ProtectionLevel: r.ProtectionLevel, WriteQuorum: int(deref(r.WriteQuorum)),
		Pool: deref(r.PoolID), SigningMode: r.SigningMode, SigningFormat: r.SigningFormat,
	}, nil
}

// RefsPage implements router.Store. The generation comes from the same statement as the
// refs: the commit CAS changes both in one transaction, so one snapshot has them agree.
func (s RouterStore) RefsPage(ctx context.Context, repo router.Repo, prefixes []string, after string, limit int) (transport.Generation, []router.Ref, error) {
	var gen int64 = -1
	var refs []router.Ref
	lim := any(nil)
	if limit > 0 {
		lim = limit
	}
	if prefixes == nil {
		prefixes = []string{}
	}
	err := SecureTx(ctx, s.Pool, repo.Org, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT r.generation, f.name, f.target
			  FROM repos r
			  LEFT JOIN LATERAL (
			    SELECT name, target FROM refs
			     WHERE repo_id = r.id AND name COLLATE "C" > $2
			       AND (cardinality($3::text[]) = 0 OR EXISTS (
			             SELECT 1 FROM unnest($3::text[]) p WHERE starts_with(name, p)))
			     ORDER BY name COLLATE "C"
			     LIMIT $4) f ON true
			 WHERE r.id = $1`, int64(repo.ID), after, prefixes, lim)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var name *string
			var target []byte
			if err := rows.Scan(&gen, &name, &target); err != nil {
				return err
			}
			if name != nil {
				refs = append(refs, router.Ref{Name: *name, Target: target})
			}
		}
		return rows.Err()
	})
	if err == nil && gen < 0 {
		err = router.ErrNotFound
	}
	return transport.Generation(gen), refs, err
}

// RefLogAfter implements router.Store.
func (s RouterStore) RefLogAfter(ctx context.Context, repo router.Repo, gen transport.Generation, limit int) ([]router.GenerationUpdates, error) {
	var out []router.GenerationUpdates
	err := SecureTx(ctx, s.Pool, repo.Org, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT generation, updates FROM ref_log
			 WHERE repo_id = $1 AND generation > $2
			 ORDER BY generation LIMIT $3`, int64(repo.ID), int64(gen), limit+1)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var g int64
			var raw []byte
			if err := rows.Scan(&g, &raw); err != nil {
				return err
			}
			u, err := reflog.Decode(raw)
			if err != nil {
				return err
			}
			out = append(out, router.GenerationUpdates{Generation: transport.Generation(g), Updates: reflog.Refs(u)})
		}
		return rows.Err()
	})
	if err == nil && len(out) > limit {
		return nil, router.ErrTooFarBack
	}
	return out, err
}

func cutOrg(path string) (org, rest string, ok bool) {
	for i := 0; i < len(path); i++ {
		if path[i] == '/' {
			return path[:i], path[i+1:], i > 0 && i < len(path)-1
		}
	}
	return "", "", false
}

// Refs implements router.Store.
func (s RouterStore) Refs(ctx context.Context, repo router.Repo) (transport.Generation, []router.Ref, error) {
	var gen int64
	var refs []router.Ref
	err := SecureTx(ctx, s.Pool, repo.Org, func(tx pgx.Tx) error {
		// REPEATABLE READ isn't needed: the generation is read first and refs can only move
		// with it, so refs newer than gen are possible but never older. Readers then see refs
		// at least as new as the generation they report, which is safe for routing (I3).
		if err := tx.QueryRow(ctx, `SELECT generation FROM repos WHERE id = $1`, int64(repo.ID)).Scan(&gen); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `SELECT name, target FROM refs WHERE repo_id = $1 ORDER BY name`, int64(repo.ID))
		if err != nil {
			return err
		}
		refs, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (router.Ref, error) {
			var x router.Ref
			return x, r.Scan(&x.Name, &x.Target)
		})
		return err
	})
	return transport.Generation(gen), refs, err
}

// Replicas implements router.Store.
func (s RouterStore) Replicas(ctx context.Context, repo router.Repo) (transport.Generation, []router.Replica, error) {
	var gen int64
	var out []router.Replica
	err := SecureTx(ctx, s.Pool, repo.Org, func(tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `SELECT generation FROM repos WHERE id = $1`, int64(repo.ID)).Scan(&gen); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `
			SELECT r.node_id, r.state, r.applied_generation,
			       (extract(epoch FROM now() - n.last_heartbeat) * 1e6)::bigint, n.state,
			       n.active_upload_packs, n.bulk_queue_depth
			  FROM replicas r JOIN nodes n ON n.id = r.node_id
			 WHERE r.repo_id = $1
			 ORDER BY r.node_id`, int64(repo.ID))
		if err != nil {
			return err
		}
		out, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (router.Replica, error) {
			var x router.Replica
			var node string
			var applied, ageMicros int64
			err := r.Scan(&node, &x.State, &applied, &ageMicros, &x.NodeState, &x.ActiveUploadPacks, &x.BulkQueueDepth)
			x.Node, x.Applied, x.HeartbeatAge = transport.NodeID(node), transport.Generation(applied), time.Duration(ageMicros)*time.Microsecond
			return x, err
		})
		return err
	})
	return transport.Generation(gen), out, err
}

// BeginTxn implements router.Store.
func (s RouterStore) BeginTxn(ctx context.Context, repo router.Repo, tx transport.TxID, routerID string, base transport.Generation, openFor time.Duration) error {
	return SecureTx(ctx, s.Pool, repo.Org, func(t pgx.Tx) error {
		_, err := t.Exec(ctx, `INSERT INTO txns (id, repo_id, org_id, router_id, state, base_generation, open_for)
			VALUES ($1, $2, $3, $4, 'preparing', $5, $6 * interval '1 microsecond')`, uuidString(tx), int64(repo.ID), repo.Org, routerID, int64(base),
			openFor.Microseconds())
		return err
	})
}

// MarkPromoted implements router.Store.
func (s RouterStore) MarkPromoted(ctx context.Context, repo router.Repo, tx transport.TxID, nodes []transport.NodeID) error {
	names := make([]string, len(nodes))
	for i, n := range nodes {
		names[i] = string(n)
	}
	return SecureTx(ctx, s.Pool, repo.Org, func(t pgx.Tx) error {
		_, err := t.Exec(ctx, `UPDATE txns SET state = 'promoted', promoted_nodes = $2 WHERE id = $1 AND state = 'preparing'`, uuidString(tx), names)
		return err
	})
}

// FinishTxn implements router.Store.
func (s RouterStore) FinishTxn(ctx context.Context, repo router.Repo, tx transport.TxID, state string) error {
	if state != "aborted" && state != "rejected" {
		return fmt.Errorf("store: finish txn as %q", state)
	}
	return SecureTx(ctx, s.Pool, repo.Org, func(t pgx.Tx) error {
		_, err := t.Exec(ctx, `UPDATE txns SET state = $2, finished_at = now() WHERE id = $1 AND finished_at IS NULL`, uuidString(tx), state)
		return err
	})
}

// Commit implements router.Store: the ref CAS transaction of design §4.1.
func (s RouterStore) Commit(ctx context.Context, req router.CommitRequest) (router.CommitResult, error) {
	res := router.CommitResult{Stale: make([]bool, len(req.Commands))}
	org := req.Repo.Org
	if err := failpoint.Inject(ctx, failpoint.RouterCommitNoOrg); err != nil {
		org = req.Repo.Org + 1<<40 // F33: commit under an org context that matches no row
	}
	err := SecureTx(ctx, s.Pool, org, func(tx pgx.Tx) error {
		var gen int64
		var readOnly bool
		var instance *string
		err := tx.QueryRow(ctx, `SELECT generation, read_only, gitdb.instance_read_only() FROM repos WHERE id = $1 FOR UPDATE`,
			int64(req.Repo.ID)).Scan(&gen, &readOnly, &instance)
		if errors.Is(err, pgx.ErrNoRows) {
			return router.ErrNoOrgContext
		}
		if err != nil {
			return err
		}
		if readOnly {
			return router.ErrReadOnly
		}
		if instance != nil {
			return &router.InstanceReadOnlyError{Reason: *instance}
		}
		var role *string
		var cred *int64
		if req.Principal.CredentialID != 0 {
			cred = &req.Principal.CredentialID
		}
		if err := tx.QueryRow(ctx, `SELECT gitdb_effective_role($1, $2, $3)`, req.Principal.ID, cred, int64(req.Repo.ID)).Scan(&role); err != nil {
			return err
		}
		if !req.Authorized {
			if role == nil || req.Principal.CapScope(int64(req.Repo.ID), auth.ParseRole(*role)) < auth.Write {
				return router.ErrForbidden
			}
			if err := actingForRole(ctx, tx, req.Principal, req.Repo, auth.Write); err != nil {
				return err
			}
		}

		var accepted []reflog.Update
		for i, c := range req.Commands {
			if !req.Atomic {
				if _, err := tx.Exec(ctx, "SAVEPOINT cmd"); err != nil {
					return err
				}
			}
			ok, err := applyCommand(ctx, tx, req.Repo, c)
			if err != nil {
				return err
			}
			if !ok {
				res.Stale[i] = true
				if req.Atomic {
					return errAtomicRejected
				}
				if _, err := tx.Exec(ctx, "ROLLBACK TO SAVEPOINT cmd"); err != nil {
					return err
				}
				continue
			}
			if !req.Atomic {
				if _, err := tx.Exec(ctx, "RELEASE SAVEPOINT cmd"); err != nil {
					return err
				}
			}
			accepted = append(accepted, reflog.FromRaw(c.Name, c.Old, c.New))
		}
		if len(accepted) == 0 {
			_, err := tx.Exec(ctx, `UPDATE txns SET state = 'rejected', finished_at = now() WHERE id = $1`, uuidString(req.Tx))
			return err
		}
		if err := tx.QueryRow(ctx, `UPDATE repos SET generation = generation + 1 WHERE id = $1 RETURNING generation`, int64(req.Repo.ID)).Scan(&gen); err != nil {
			return err
		}
		updates, err := reflog.Encode(accepted)
		if err != nil {
			return err
		}
		via := req.Via
		if via == "" {
			via = "git"
		}
		var key *string
		if req.IdempotencyKey != "" {
			key = &req.IdempotencyKey
		}
		if _, err := tx.Exec(ctx, `INSERT INTO ref_log (repo_id, org_id, generation, txid, updates, principal_id, credential_id, auth_method,
				via, idempotency_key, acting_for_principal_id, pull_request)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)`,
			int64(req.Repo.ID), req.Repo.Org, gen, uuidString(req.Tx), updates, req.Principal.ID, cred, req.Principal.Method,
			via, key, actingFor(req.Principal), req.PullRequest); err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `UPDATE txns SET state = 'committed', commit_generation = $2, finished_at = now()
			WHERE id = $1 AND state = 'promoted'`, uuidString(req.Tx), gen)
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			return fmt.Errorf("store: txn %s is not promoted", req.Tx)
		}
		if err := commitSecrets(ctx, tx, req, gen); err != nil {
			return err
		}
		res.Generation = transport.Generation(gen)
		return failpoint.Inject(ctx, failpoint.RouterCommitLostBefore)
	})
	if err == nil {
		if ferr := failpoint.Inject(ctx, failpoint.RouterCommitLostAck); ferr != nil {
			err = ferr
		}
	}
	if errors.Is(err, errAtomicRejected) {
		// An atomic push with a stale command commits nothing; close the txn separately.
		return res, s.FinishTxn(ctx, req.Repo, req.Tx, "rejected")
	}
	if err != nil && res.Generation != 0 {
		// The body ran to the end, so the error came from COMMIT or later and PostgreSQL
		// may or may not have committed (F12).
		return s.resolveCommit(ctx, req, res, err)
	}
	return res, err
}

// resolveCommit settles a commit whose outcome is unknown (design F12), for example because
// the connection broke between COMMIT and its acknowledgement during a Patroni failover. It
// retries on fresh connections until ctx ends. If the txn is still promoted it is fenced to
// aborted: that UPDATE waits for the row lock, so a COMMIT still in flight on the old
// connection finishes first, and is then seen as committed.
func (s RouterStore) resolveCommit(ctx context.Context, req router.CommitRequest, res router.CommitResult, cause error) (router.CommitResult, error) {
	for {
		var state string
		var gen *int64
		err := SecureTx(ctx, s.Pool, req.Repo.Org, func(tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, `UPDATE txns SET state = 'aborted', finished_at = now()
				WHERE id = $1 AND state = 'promoted'`, uuidString(req.Tx)); err != nil {
				return err
			}
			return tx.QueryRow(ctx, `SELECT state, commit_generation FROM txns WHERE id = $1`, uuidString(req.Tx)).Scan(&state, &gen)
		})
		switch {
		case err == nil && state == "committed" && gen != nil:
			res.Generation = transport.Generation(*gen)
			return res, nil
		case err == nil:
			return router.CommitResult{}, fmt.Errorf("store: commit of txn %s did not happen (now %s): %w", req.Tx, state, cause)
		}
		select {
		case <-ctx.Done():
			return router.CommitResult{}, fmt.Errorf("store: commit of txn %s is unresolved: %w", req.Tx, errors.Join(cause, err))
		case <-time.After(200 * time.Millisecond):
		}
	}
}

var errAtomicRejected = errors.New("atomic push rejected")

// applyCommand runs one command's CAS and reports whether exactly one row matched.
func applyCommand(ctx context.Context, tx pgx.Tx, repo router.Repo, c router.CommitCommand) (bool, error) {
	var sql string
	var args []any
	switch {
	case isZero(c.Old) && !isZero(c.New):
		sql, args = `INSERT INTO refs (repo_id, org_id, name, target) VALUES ($1, $2, $3, $4) ON CONFLICT DO NOTHING`,
			[]any{int64(repo.ID), repo.Org, c.Name, c.New}
	case isZero(c.New) && !isZero(c.Old):
		sql, args = `DELETE FROM refs WHERE repo_id = $1 AND name = $2 AND target = $3`, []any{int64(repo.ID), c.Name, c.Old}
	case !isZero(c.Old) && !isZero(c.New):
		sql, args = `UPDATE refs SET target = $3 WHERE repo_id = $1 AND name = $2 AND target = $4`, []any{int64(repo.ID), c.Name, c.New, c.Old}
	default:
		return false, fmt.Errorf("store: command for %s has neither old nor new", strconv.Quote(c.Name))
	}
	tag, err := tx.Exec(ctx, sql, args...)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() == 1, nil
}

func isZero(b []byte) bool {
	for _, c := range b {
		if c != 0 {
			return false
		}
	}
	return true
}

// RefRules implements router.Store: the repo's own rules and its org's (repo_id NULL).
func (s RouterStore) RefRules(ctx context.Context, repo router.Repo) ([]router.RefRule, error) {
	var out []router.RefRule
	err := SecureTx(ctx, s.Pool, repo.Org, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT pattern, block_force, block_delete, min_role, admin_bypass FROM ref_rules
			WHERE org_id = $1 AND (repo_id IS NULL OR repo_id = $2) ORDER BY id`, repo.Org, int64(repo.ID))
		if err != nil {
			return err
		}
		out, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (router.RefRule, error) {
			var x router.RefRule
			var role string
			err := r.Scan(&x.Pattern, &x.BlockForce, &x.BlockDelete, &role, &x.AdminBypass)
			x.MinRole = auth.ParseRole(role)
			return x, err
		})
		return err
	})
	return out, err
}

func deref[T any](p *T) T {
	var zero T
	if p == nil {
		return zero
	}
	return *p
}
