package store

import (
	"context"
	"encoding/hex"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/hyperspike/gitdb/internal/adminapi"
	"github.com/hyperspike/gitdb/internal/auth"
)

// SetOrgProtectionDefault implements adminapi.ProtectionStore.
func (s AdminStore) SetOrgProtectionDefault(ctx context.Context, actor *auth.Principal, org int64, level string) error {
	_, err := s.Pool.Exec(ctx, `SELECT gitdb.admin_set_org_protection_default($1, $2, $3, $4)`, actor.ID, cred(actor), org, level)
	return adminErr(err)
}

// CreateBypassApproval implements adminapi.ProtectionStore.
func (s AdminStore) CreateBypassApproval(ctx context.Context, actor *auth.Principal, org, repo int64, id, note string, expires time.Time) error {
	return s.inOrg(ctx, org, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `SELECT gitdb.admin_create_bypass_approval($1, $2, $3, $4, $5, $6, $7)`,
			actor.ID, cred(actor), org, repo, id, note, expires)
		return err
	})
}

// ListSecretFindings implements adminapi.ProtectionStore.
func (s AdminStore) ListSecretFindings(ctx context.Context, actor *auth.Principal, org int64, repo *int64, state string) ([]adminapi.SecretFinding, error) {
	var st *string
	if state != "" {
		st = &state
	}
	var out []adminapi.SecretFinding
	err := s.inOrg(ctx, org, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT id, repo, rule_id, category, coalesce(path, ''), coalesce(line, 0), commit_oid, state,
			coalesce(bypass_reason, ''), coalesce(pusher, ''), coalesce(generation, 0), created_at
			FROM gitdb.admin_list_secret_findings($1, $2, $3, $4, $5)`, actor.ID, cred(actor), org, repo, st)
		if err != nil {
			return err
		}
		out, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (adminapi.SecretFinding, error) {
			var (
				f      adminapi.SecretFinding
				commit []byte
			)
			err := r.Scan(&f.ID, &f.Repo, &f.RuleID, &f.Category, &f.Path, &f.Line, &commit, &f.State, &f.BypassReason,
				&f.Pusher, &f.Generation, &f.CreatedAt)
			f.Commit = hex.EncodeToString(commit)
			return f, err
		})
		return err
	})
	return out, err
}

// ResolveSecretFinding implements adminapi.ProtectionStore.
func (s AdminStore) ResolveSecretFinding(ctx context.Context, actor *auth.Principal, org, finding int64, state string) error {
	return s.inOrg(ctx, org, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `SELECT gitdb.admin_resolve_secret_finding($1, $2, $3, $4, $5)`, actor.ID, cred(actor), org, finding, state)
		return err
	})
}

// SetWriteQuorum implements adminapi.ProtectionStore.
func (s AdminStore) SetWriteQuorum(ctx context.Context, actor *auth.Principal, org, repo int64, quorum int) error {
	var q *int
	if quorum > 0 {
		q = &quorum
	}
	return s.inOrg(ctx, org, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `SELECT gitdb.admin_set_write_quorum($1, $2, $3, $4)`, actor.ID, cred(actor), repo, q)
		return err
	})
}
