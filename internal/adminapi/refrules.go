package adminapi

import (
	"context"

	"github.com/hyperspike/gitdb/internal/auth"
)

// RefRule is a ref rule as the API shows it (design §11.3). Repo is empty for an org rule.
type RefRule struct {
	ID          int64  `json:"id"`
	Repo        string `json:"repo,omitempty"`
	RepoID      int64  `json:"repo_id,omitempty"`
	Pattern     string `json:"pattern"`
	BlockForce  bool   `json:"block_force"`
	BlockDelete bool   `json:"block_delete"`
	MinRole     string `json:"min_role"`
	AdminBypass bool   `json:"admin_bypass"`
}

// RefRuleStore is the API's ref-rule storage.
type RefRuleStore interface {
	CreateRefRule(ctx context.Context, actor *auth.Principal, org int64, repo *int64, r RefRule) (int64, error)
	ListRefRules(ctx context.Context, actor *auth.Principal, org int64, repo *int64) ([]RefRule, error)
	DeleteRefRule(ctx context.Context, actor *auth.Principal, org, rule int64) error
}

func (a *API) createRefRule(r *request) (any, error) {
	o, err := a.org(r)
	if err != nil {
		return nil, err
	}
	var in struct {
		Repo        string `json:"repo"`
		Pattern     string `json:"pattern"`
		BlockForce  *bool  `json:"block_force"`
		BlockDelete *bool  `json:"block_delete"`
		MinRole     string `json:"min_role"`
		AdminBypass bool   `json:"admin_bypass"`
	}
	if err := decode(r, &in); err != nil {
		return nil, err
	}
	if err := auth.CheckRefPattern(in.Pattern); err != nil {
		return nil, bad("%v", err)
	}
	rule := RefRule{Pattern: in.Pattern, BlockForce: true, BlockDelete: true, MinRole: "write", AdminBypass: in.AdminBypass}
	if in.BlockForce != nil {
		rule.BlockForce = *in.BlockForce
	}
	if in.BlockDelete != nil {
		rule.BlockDelete = *in.BlockDelete
	}
	if in.MinRole != "" {
		rule.MinRole = in.MinRole
	}
	if rule.MinRole != "write" && rule.MinRole != "admin" {
		return nil, bad("min_role must be write or admin")
	}
	repo, err := a.optionalRepo(r, o, in.Repo)
	if err != nil {
		return nil, err
	}
	id, err := a.cfg.Store.CreateRefRule(r.ctx, r.actor, o.ID, repo, rule)
	if err != nil {
		return nil, err
	}
	return map[string]any{"id": id}, nil
}

func (a *API) listRefRules(r *request) (any, error) {
	o, err := a.org(r)
	if err != nil {
		return nil, err
	}
	repo, err := a.optionalRepo(r, o, r.URL.Query().Get("repo"))
	if err != nil {
		return nil, err
	}
	rules, err := a.cfg.Store.ListRefRules(r.ctx, r.actor, o.ID, repo)
	if rules == nil {
		rules = []RefRule{}
	}
	return rules, err
}

func (a *API) deleteRefRule(r *request) (any, error) {
	o, err := a.org(r)
	if err != nil {
		return nil, err
	}
	id, err := pathID(r, "id")
	if err != nil {
		return nil, err
	}
	return nil, a.cfg.Store.DeleteRefRule(r.ctx, r.actor, o.ID, id)
}

// optionalRepo resolves a repo name within the org, or nil for "".
func (a *API) optionalRepo(r *request, o Org, name string) (*int64, error) {
	if name == "" {
		return nil, nil
	}
	rp, err := a.cfg.Store.RepoByPath(r.ctx, o.ID, o.Name+"/"+name)
	if err != nil {
		return nil, err
	}
	return &rp.ID, nil
}
