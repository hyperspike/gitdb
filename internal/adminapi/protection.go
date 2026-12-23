package adminapi

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"time"

	"github.com/hyperspike/gitdb/internal/auth"
)

// SecretFinding is a finding as the API lists it (design §11.9). It never holds the secret.
type SecretFinding struct {
	ID           int64     `json:"id"`
	Repo         string    `json:"repo"`
	RuleID       string    `json:"rule_id"`
	Category     string    `json:"category"`
	Path         string    `json:"path,omitempty"`
	Line         int       `json:"line,omitempty"`
	Commit       string    `json:"commit,omitempty"`
	State        string    `json:"state"`
	BypassReason string    `json:"bypass_reason,omitempty"`
	Pusher       string    `json:"pusher,omitempty"`
	Generation   int64     `json:"generation,omitempty"`
	CreatedAt    time.Time `json:"created_at"`
}

// ProtectionStore is the Store's protection-level part (M3.A4).
type ProtectionStore interface {
	SetOrgProtectionDefault(ctx context.Context, actor *auth.Principal, org int64, level string) error
	CreateBypassApproval(ctx context.Context, actor *auth.Principal, org, repo int64, id, note string, expires time.Time) error
	ListSecretFindings(ctx context.Context, actor *auth.Principal, org int64, repo *int64, state string) ([]SecretFinding, error)
	ResolveSecretFinding(ctx context.Context, actor *auth.Principal, org, finding int64, state string) error
	// SetWriteQuorum raises a repo's write quorum above the cluster's (F14); 0 resets it.
	SetWriteQuorum(ctx context.Context, actor *auth.Principal, org, repo int64, quorum int) error
}

func (a *API) setWriteQuorum(r *request) (any, error) {
	o, rp, err := a.repo(r)
	if err != nil {
		return nil, err
	}
	var in struct {
		Quorum int `json:"quorum"` // 0 uses the cluster's write_quorum
	}
	if err := decode(r, &in); err != nil {
		return nil, err
	}
	return map[string]int{"write_quorum": in.Quorum}, a.cfg.Store.SetWriteQuorum(r.ctx, r.actor, o.ID, rp.ID, in.Quorum)
}

func (a *API) setOrgProtectionDefault(r *request) (any, error) {
	o, err := a.org(r)
	if err != nil {
		return nil, err
	}
	var in struct {
		Level string `json:"level"`
	}
	if err := decode(r, &in); err != nil {
		return nil, err
	}
	return map[string]string{"default_protection_level": in.Level},
		a.cfg.Store.SetOrgProtectionDefault(r.ctx, r.actor, o.ID, in.Level)
}

// createBypassApproval issues a single-use approval for one secret-scan bypass on a
// restricted or regulated repo (design §11.6). Another principal must push with it.
func (a *API) createBypassApproval(r *request) (any, error) {
	o, rp, err := a.repo(r)
	if err != nil {
		return nil, err
	}
	var in struct {
		Note      string `json:"note"`
		ExpiresIn string `json:"expires_in"` // Go duration; default 24h, at most 7 days
	}
	if err := decode(r, &in); err != nil {
		return nil, err
	}
	ttl := 24 * time.Hour
	if in.ExpiresIn != "" {
		if ttl, err = time.ParseDuration(in.ExpiresIn); err != nil || ttl <= 0 {
			return nil, bad("bad expires_in %q", in.ExpiresIn)
		}
	}
	id, expires, err := a.CreateBypassApproval(r.ctx, r.actor, o.ID, rp.ID, in.Note, ttl)
	if err != nil {
		return nil, err
	}
	return map[string]any{"id": id, "expires_at": expires, "push_option": BypassApprovalOption + id}, nil
}

// BypassApprovalOption is the push option a bypass approval is pushed with, before its id.
const BypassApprovalOption = "gitdb.secret-bypass-approval=" // #nosec G101 -- a push option's name, not a credential

// CreateBypassApproval issues a bypass approval for repo, living ttl, for the REST and gRPC
// APIs alike; it gives the approval's id and expiry.
func (a *API) CreateBypassApproval(ctx context.Context, actor *auth.Principal, org, repo int64, note string, ttl time.Duration) (string, time.Time, error) {
	var b [12]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", time.Time{}, err
	}
	id := "apr_" + hex.EncodeToString(b[:])
	expires := a.cfg.Clock.Now().Add(ttl).UTC()
	if err := a.cfg.Store.CreateBypassApproval(ctx, actor, org, repo, id, note, expires); err != nil {
		return "", time.Time{}, err
	}
	return id, expires, nil
}

func (a *API) listSecretFindings(r *request) (any, error) {
	o, err := a.org(r)
	if err != nil {
		return nil, err
	}
	repo, err := a.optionalRepo(r, o, r.URL.Query().Get("repo"))
	if err != nil {
		return nil, err
	}
	out, err := a.cfg.Store.ListSecretFindings(r.ctx, r.actor, o.ID, repo, r.URL.Query().Get("state"))
	if out == nil {
		out = []SecretFinding{}
	}
	return out, err
}

func (a *API) resolveSecretFinding(r *request) (any, error) {
	o, err := a.org(r)
	if err != nil {
		return nil, err
	}
	id, err := pathID(r, "id")
	if err != nil {
		return nil, err
	}
	var in struct {
		State string `json:"state"`
	}
	if err := decode(r, &in); err != nil {
		return nil, err
	}
	return map[string]string{"state": in.State}, a.cfg.Store.ResolveSecretFinding(r.ctx, r.actor, o.ID, id, in.State)
}
