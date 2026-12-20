package adminapi

import (
	"context"
	"encoding/json"
	"net/url"
	"strings"
	"time"

	"github.com/hyperspike/gitdb/internal/auth"
)

// Issuer is a trusted issuer as the API shows it.
type Issuer struct {
	ID               int64  `json:"id"`
	Kind             string `json:"kind"`
	Issuer           string `json:"issuer"`
	Audience         string `json:"audience,omitempty"`
	Org              string `json:"org,omitempty"`
	Login            bool   `json:"login,omitempty"`
	AutoProvision    bool   `json:"auto_provision,omitempty"`
	PrincipalPattern string `json:"principal_pattern,omitempty"`
	Disabled         bool   `json:"disabled,omitempty"`
	UserTokens       bool   `json:"user_tokens,omitempty"`
}

// TrustPolicy is a trust policy as the API shows it.
type TrustPolicy struct {
	ID             int64             `json:"id"`
	Issuer         string            `json:"issuer"`
	Claims         map[string]string `json:"claims"`
	ServiceAccount string            `json:"service_account"`
	Scope          json.RawMessage   `json:"scope"`
	Description    string            `json:"description,omitempty"`
	Disabled       bool              `json:"disabled,omitempty"`
	CreatedAt      time.Time         `json:"created_at"`
}

// FederationStore is the Store's OIDC part (M3.O2).
type FederationStore interface {
	AddOIDCIssuer(ctx context.Context, actor *auth.Principal, issuer, audience string, org *int64, login, autoProvision, userTokens bool) (int64, error)
	ListIssuers(ctx context.Context, actor *auth.Principal) ([]Issuer, error)
	DisableIssuer(ctx context.Context, actor *auth.Principal, id int64) error
	AddTrustPolicy(ctx context.Context, actor *auth.Principal, issuer int64, claims map[string]string, principal int64, scope json.RawMessage, desc string) (int64, error)
	ListTrustPolicies(ctx context.Context, actor *auth.Principal, org int64) ([]TrustPolicy, error)
	DisableTrustPolicy(ctx context.Context, actor *auth.Principal, org, id int64) error
}

func (a *API) addOIDCIssuer(r *request, issuer, audience, org string, login, autoProvision, userTokens bool) (any, error) {
	u, err := url.Parse(issuer)
	if err != nil || u.Host == "" || u.RawQuery != "" || u.Fragment != "" || (u.Scheme != "https" && u.Scheme != "http") {
		return nil, bad("issuer must be an https URL")
	}
	if audience == "" {
		return nil, bad("audience is required")
	}
	if autoProvision && !login && !userTokens {
		return nil, bad("auto_provision needs login or user_tokens")
	}
	if (login || userTokens) && org != "" {
		return nil, bad("a login or user-token issuer is site-wide")
	}
	var orgID *int64
	if org != "" {
		o, err := a.cfg.Store.OrgByName(r.ctx, org)
		if err != nil {
			return nil, err
		}
		orgID = &o.ID
	}
	id, err := a.cfg.Store.AddOIDCIssuer(r.ctx, r.actor, issuer, audience, orgID, login, autoProvision, userTokens)
	if err != nil {
		return nil, err
	}
	return map[string]any{"id": id}, nil
}

func (a *API) listIssuers(r *request) (any, error) {
	out, err := a.cfg.Store.ListIssuers(r.ctx, r.actor)
	if out == nil {
		out = []Issuer{}
	}
	return out, err
}

func (a *API) disableIssuer(r *request) (any, error) {
	id, err := pathID(r, "id")
	if err != nil {
		return nil, err
	}
	return nil, a.cfg.Store.DisableIssuer(r.ctx, r.actor, id)
}

func (a *API) addTrustPolicy(r *request) (any, error) {
	o, err := a.org(r)
	if err != nil {
		return nil, err
	}
	var in struct {
		Issuer         int64             `json:"issuer"`
		ServiceAccount string            `json:"service_account"` // "name" or "org/name"
		Claims         map[string]string `json:"claims"`
		Scope          *tokenScope       `json:"scope"`
		Description    string            `json:"description"`
	}
	if err := decode(r, &in); err != nil {
		return nil, err
	}
	if len(in.Claims) == 0 {
		return nil, bad("claims must name at least one claim")
	}
	for k, v := range in.Claims {
		if k == "" || v == "" {
			return nil, bad("claims need names and values")
		}
	}
	sa := in.ServiceAccount
	if !strings.Contains(sa, "/") {
		sa = o.Name + "/" + sa
	}
	if !strings.HasPrefix(sa, o.Name+"/") {
		return nil, bad("service_account must belong to %s", o.Name)
	}
	pid, err := a.cfg.Store.PrincipalID(r.ctx, r.actor, sa)
	if err != nil {
		return nil, err
	}
	scope, err := scopeJSON(in.Scope)
	if err != nil {
		return nil, err
	}
	id, err := a.cfg.Store.AddTrustPolicy(r.ctx, r.actor, in.Issuer, in.Claims, pid, scope, in.Description)
	if err != nil {
		return nil, err
	}
	return map[string]any{"id": id}, nil
}

func (a *API) listTrustPolicies(r *request) (any, error) {
	o, err := a.org(r)
	if err != nil {
		return nil, err
	}
	out, err := a.cfg.Store.ListTrustPolicies(r.ctx, r.actor, o.ID)
	if out == nil {
		out = []TrustPolicy{}
	}
	return out, err
}

func (a *API) disableTrustPolicy(r *request) (any, error) {
	o, err := a.org(r)
	if err != nil {
		return nil, err
	}
	id, err := pathID(r, "id")
	if err != nil {
		return nil, err
	}
	return nil, a.cfg.Store.DisableTrustPolicy(r.ctx, r.actor, o.ID, id)
}
