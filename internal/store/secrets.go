package store

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/hyperspike/gitdb/internal/router"
	"github.com/hyperspike/gitdb/internal/transport"
)

// LeakedCredential implements router.Store.
func (s RouterStore) LeakedCredential(ctx context.Context, lookup []byte) (int64, error) {
	var id *int64
	if err := s.Pool.QueryRow(ctx, `SELECT gitdb.lookup_leaked_credential($1)`, lookup).Scan(&id); err != nil {
		return 0, err
	}
	if id == nil {
		return 0, nil
	}
	return *id, nil
}

// CheckBypassApproval implements router.Store.
func (s RouterStore) CheckBypassApproval(ctx context.Context, repo router.Repo, pusher int64, approval string) (bool, error) {
	var ok bool
	err := SecureTx(ctx, s.Pool, repo.Org, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM secret_bypass_approvals
			WHERE id = $1 AND repo_id = $2 AND approved_by <> $3 AND used_txid IS NULL AND expires_at > now())`,
			approval, int64(repo.ID), pusher).Scan(&ok)
	})
	return ok, err
}

// RecordBlockedFindings implements router.Store.
func (s RouterStore) RecordBlockedFindings(ctx context.Context, repo router.Repo, txid transport.TxID, pusher int64, findings []router.Finding) error {
	return SecureTx(ctx, s.Pool, repo.Org, func(tx pgx.Tx) error {
		return insertFindings(ctx, tx, repo, txid, nil, &pusher, findings)
	})
}

// ImportScan implements router.Store.
func (s RouterStore) ImportScan(ctx context.Context, repo router.Repo) (router.ImportScan, error) {
	var (
		out      router.ImportScan
		attempts *int32
		lastErr  *string
		next     *time.Time
		rules    []byte
	)
	err := SecureTx(ctx, s.Pool, repo.Org, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT jobs, pending, attempts, last_error, next_at, live_tokens, rules FROM gitdb.import_scan($1)`, int64(repo.ID)).
			Scan(&out.Jobs, &out.Pending, &attempts, &lastErr, &next, &out.LiveTokens, &rules)
	})
	if err != nil {
		return out, err
	}
	if attempts != nil {
		out.Attempts = *attempts
	}
	if lastErr != nil {
		out.LastError = *lastErr
	}
	if next != nil {
		out.NextAttempt = *next
	}
	return out, json.Unmarshal(rules, &out.Rules)
}

// commitSecrets writes the secret scan's outcome inside the CAS transaction (design §11.9):
// findings with the new generation, the bypass approval's use, audit rows for a skip and for
// bypasses, a rescan job for a skip, and a notification for listeners.
func commitSecrets(ctx context.Context, tx pgx.Tx, req router.CommitRequest, gen int64) error {
	out := req.Secrets
	if len(out.Findings) == 0 && out.Skipped == "" {
		return nil
	}
	pusher := req.Principal.ID
	var cred *int64
	if req.Principal.CredentialID != 0 {
		cred = &req.Principal.CredentialID
	}
	if out.Approval != "" {
		tag, err := tx.Exec(ctx, `UPDATE secret_bypass_approvals SET used_txid = $1, used_at = now()
			WHERE id = $2 AND repo_id = $3 AND used_txid IS NULL AND expires_at > now()`, uuidString(req.Tx), out.Approval, int64(req.Repo.ID))
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			return router.ErrBypassApprovalUsed
		}
	}
	if err := insertFindings(ctx, tx, req.Repo, req.Tx, &gen, &pusher, out.Findings); err != nil {
		return err
	}
	audit := func(action string, target map[string]any) error {
		t, err := json.Marshal(target)
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `INSERT INTO audit_log (org_id, actor_id, credential_id, action, target) VALUES ($1, $2, $3, $4, $5)`,
			req.Repo.Org, pusher, cred, action, t)
		return err
	}
	var bypassed []string
	for _, f := range out.Findings {
		if f.State == router.FindingBypassed {
			bypassed = append(bypassed, f.RuleID)
		}
	}
	if len(bypassed) > 0 {
		if err := audit("secret_scan.bypass", map[string]any{"repo": int64(req.Repo.ID), "txid": uuidString(req.Tx),
			"generation": gen, "rules": bypassed, "reason": out.Findings[0].BypassReason, "approval": out.Approval}); err != nil {
			return err
		}
	}
	if out.Skipped != "" {
		if err := audit("secret_scan.skipped", map[string]any{"repo": int64(req.Repo.ID), "txid": uuidString(req.Tx),
			"generation": gen, "reason": out.Skipped}); err != nil {
			return err
		}
		reason := "skipped"
		if out.Skipped == transport.SkipImport {
			reason = "import"
		}
		exclude := out.Exclude
		if exclude == nil {
			exclude = [][]byte{}
		}
		if _, err := tx.Exec(ctx, `INSERT INTO secret_scan_queue (org_id, repo_id, reason, generation, tips, exclude, txid, principal_id)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8)`,
			req.Repo.Org, int64(req.Repo.ID), reason, gen, out.Tips, exclude, uuidString(req.Tx), pusher); err != nil {
			return err
		}
	}
	payload, err := json.Marshal(map[string]any{"repo": int64(req.Repo.ID), "generation": gen, "findings": len(out.Findings),
		"bypassed": len(bypassed), "skipped": out.Skipped})
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `SELECT pg_notify('gitdb_secret_findings', $1)`, string(payload))
	return err
}

func insertFindings(ctx context.Context, tx pgx.Tx, repo router.Repo, txid transport.TxID, gen, pusher *int64, findings []router.Finding) error {
	for _, f := range findings {
		var cred *int64
		if f.CredentialID != 0 {
			cred = &f.CredentialID
		}
		var reason *string
		if f.BypassReason != "" {
			reason = &f.BypassReason
		}
		if _, err := tx.Exec(ctx, `INSERT INTO secret_findings (org_id, repo_id, txid, generation, rule_id, category, fingerprint,
			blob_oid, commit_oid, path, line, state, bypass_reason, principal_id, credential_id)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15)`,
			repo.Org, int64(repo.ID), uuidString(txid), gen, f.RuleID, f.Category, f.Fingerprint, f.BlobOID, nilIfEmpty(f.CommitOID),
			f.Path, f.Line, f.State, reason, pusher, cred); err != nil {
			return fmt.Errorf("store: insert finding: %w", err)
		}
	}
	return nil
}

func nilIfEmpty(b []byte) []byte {
	if len(b) == 0 {
		return nil
	}
	return b
}
