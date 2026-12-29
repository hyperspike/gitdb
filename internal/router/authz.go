package router

import (
	"context"
	"errors"
	"slices"
	"strings"

	"github.com/hyperspike/gitdb/internal/auth"
	"github.com/hyperspike/gitdb/internal/authzprovider"
	"github.com/hyperspike/gitdb/internal/telemetry"
)

// AuthzProvider is the forge's authorization (M5.A1); *authzprovider.Client satisfies it.
// With one configured, it replaces gitdb's grants, teams and ref-rule admission everywhere
// the router authorizes: git over HTTPS and SSH, and the public API.
type AuthzProvider interface {
	// Check decides, from a cached answer while it is valid.
	Check(ctx context.Context, r authzprovider.Request) (authzprovider.Decision, error)
	// Fresh decides with the provider itself, for the commit-time re-check.
	Fresh(ctx context.Context, r authzprovider.Request) (authzprovider.Decision, error)
	// LFSAuthenticate is the caller's access to the repo's Git LFS files at the forge.
	LFSAuthenticate(ctx context.Context, r authzprovider.Request) (authzprovider.LFSAuth, error)
	// CountExchange counts one exchange a Decision.Count answer admits (exchange.go).
	CountExchange(ctx context.Context, r authzprovider.Request, x authzprovider.Exchange) (authzprovider.Decision, error)
}

// ErrAuthzUnavailable means the provider couldn't answer and nothing cached could. Callers report
// it as retryable, never as a decision.
var ErrAuthzUnavailable = errors.New("router: authorization provider unavailable")

func providerRequest(ctx context.Context, repo Repo, p *auth.Principal, op authzprovider.Op, ref string) authzprovider.Request {
	r := authzprovider.Request{Org: repo.Org, Repo: int64(repo.ID), RepoPath: repo.Path, Op: op, Ref: ref,
		ClientIP: telemetry.ClientAddr(ctx)}
	if p != nil {
		r.Principal, r.Credential, r.AuthMethod, r.ActingFor = p.ID, p.CredentialID, p.Method, p.ActingFor
		r.Subject, r.ActingForName = p.Subject, p.ActingForName
	}
	return r
}

// role is p's effective role on repo: from gitdb's grants, or with a provider, the highest of
// admin, write and read it allows.
func (r *Router) role(ctx context.Context, repo Repo, p *auth.Principal) (auth.Role, error) {
	role, _, err := r.roleCounted(ctx, repo, p)
	return role, err
}

// roleCounted is role, and whether the provider's answer asked for the caller's exchanges to
// be counted (exchange.go).
func (r *Router) roleCounted(ctx context.Context, repo Repo, p *auth.Principal) (_ auth.Role, count bool, _ error) {
	if r.cfg.Provider == nil {
		role, err := r.cfg.Authz.Role(ctx, repo.Org, int64(repo.ID), repo.PublicRead, p)
		if err != nil || p == nil || p.ActingFor == 0 {
			return role, false, err
		}
		// Acting for a user (M5.A3): the lesser of the service's role and the user's.
		user, err := r.cfg.Authz.Role(ctx, repo.Org, int64(repo.ID), repo.PublicRead, &auth.Principal{ID: p.ActingFor, Kind: "user", Method: p.Method})
		return min(role, user), false, err
	}
	if p != nil && p.OrgLimit != 0 && p.OrgLimit != repo.Org {
		return auth.NoAccess, false, nil // an org CA's certificate is for that org only (design §11.5)
	}
	for _, x := range []struct {
		op   authzprovider.Op
		role auth.Role
	}{{authzprovider.Admin, auth.Admin}, {authzprovider.Write, auth.Write}, {authzprovider.Read, auth.Read}} {
		d, err := r.cfg.Provider.Check(ctx, providerRequest(ctx, repo, p, x.op, ""))
		if err != nil {
			return auth.NoAccess, false, errors.Join(ErrAuthzUnavailable, err)
		}
		if d.Allow {
			return p.CapScope(int64(repo.ID), x.role), d.Count, nil
		}
	}
	return auth.NoAccess, false, nil
}

// providerAdmit is admitRefs with a provider (M5.A1): each command needs write on its ref,
// a delete needs delete-ref, and an update the provider won't let force goes to the hook
// runner's force-push check. A credential's or trust policy's ref patterns still narrow it.
func (r *Router) providerAdmit(ctx context.Context, repo Repo, p *auth.Principal, cmds []*command) (live []*command, blockForce []string, err error) {
	deny := func(c *command, d authzprovider.Decision, reason, fallback string) {
		msg := fallback
		if d.Reason != "" {
			msg = msgHook + ": " + d.Reason
		}
		c.refuse(reason, msg)
	}
	for _, c := range cmds {
		if p != nil && len(p.Scope.RefPatterns) > 0 && !auth.MatchAnyRef(p.Scope.RefPatterns, c.Name) {
			c.refuse(reasonForbidden, msgRefScope)
			continue
		}
		d, err := r.cfg.Provider.Check(ctx, providerRequest(ctx, repo, p, authzprovider.Write, c.Name))
		if err != nil {
			return nil, nil, errors.Join(ErrAuthzUnavailable, err)
		}
		if !d.Allow {
			deny(c, d, reasonForbidden, msgForbidden)
			continue
		}
		switch {
		case c.isDelete():
			d, err := r.cfg.Provider.Check(ctx, providerRequest(ctx, repo, p, authzprovider.DeleteRef, c.Name))
			if err != nil {
				return nil, nil, errors.Join(ErrAuthzUnavailable, err)
			}
			if !d.Allow {
				deny(c, d, reasonRefRule, msgRefNoDelete)
			}
		case !c.isCreate():
			d, err := r.cfg.Provider.Check(ctx, providerRequest(ctx, repo, p, authzprovider.ForcePush, c.Name))
			if err != nil {
				return nil, nil, errors.Join(ErrAuthzUnavailable, err)
			}
			if !d.Allow {
				blockForce = append(blockForce, c.Name)
			}
		}
	}
	live = slices.DeleteFunc(slices.Clone(cmds), func(c *command) bool { return c.Result != "" })
	return live, blockForce, nil
}

// providerRecheck is the commit-time access re-check with a provider (design §11.4): write on
// every ref about to commit, asked afresh, so a revocation is never outlived by a cached
// answer. allowed is false on a deny; an unreachable provider is an error.
func (r *Router) providerRecheck(ctx context.Context, repo Repo, p *auth.Principal, refs []string) (allowed bool, err error) {
	for _, ref := range refs {
		d, err := r.cfg.Provider.Fresh(ctx, providerRequest(ctx, repo, p, authzprovider.Write, ref))
		if err != nil {
			return false, errors.Join(ErrAuthzUnavailable, err)
		}
		if !d.Allow {
			return false, nil
		}
	}
	return true, nil
}

// importAllowed asks the provider, afresh, whether p may land an import in repo now. Without a
// provider nobody may: only a forge can say that a repo is being imported.
func (r *Router) importAllowed(ctx context.Context, repo Repo, p *auth.Principal) (bool, error) {
	if r.cfg.Provider == nil || p == nil || (p.OrgLimit != 0 && p.OrgLimit != repo.Org) {
		return false, nil
	}
	d, err := r.cfg.Provider.Fresh(ctx, providerRequest(ctx, repo, p, authzprovider.Import, ""))
	if err != nil {
		return false, errors.Join(ErrAuthzUnavailable, err)
	}
	return d.Allow, nil
}

// importAdmit is providerAdmit for an import: the provider's one answer covers every ref, and
// only the credential's own ref patterns narrow it.
func (r *Router) importAdmit(ctx context.Context, repo Repo, p *auth.Principal, cmds []*command) ([]*command, error) {
	ok, err := r.importAllowed(ctx, repo, p)
	if err != nil {
		return nil, err
	}
	for _, c := range cmds {
		switch {
		case !ok:
			c.refuse(reasonForbidden, msgForbidden)
		case len(p.Scope.RefPatterns) > 0 && !auth.MatchAnyRef(p.Scope.RefPatterns, c.Name):
			c.refuse(reasonForbidden, msgRefScope)
		}
	}
	return slices.DeleteFunc(slices.Clone(cmds), func(c *command) bool { return c.Result != "" }), nil
}

// reservedRefs are the namespaces only the forge writes (M5.M1): pull request heads and
// merges, and merge-queue candidates.
var reservedRefs = []string{"refs/pull/", "refs/merge-queue/"}

const msgReservedRef = "gitdb: refs/pull/ and refs/merge-queue/ are written by the forge"

func reservedRef(name string) bool {
	for _, p := range reservedRefs {
		if strings.HasPrefix(name, p) {
			return true
		}
	}
	return false
}

// admitReserved refuses commands on reserved refs unless p is the forge. With an
// AuthzProvider the forge decides instead, so this runs only without one.
func (r *Router) admitReserved(ctx context.Context, p *auth.Principal, cmds []*command) ([]*command, error) {
	if !slices.ContainsFunc(cmds, func(c *command) bool { return reservedRef(c.Name) }) {
		return cmds, nil
	}
	forge, err := r.cfg.Store.ForgeService(ctx, p)
	if err != nil || forge {
		return cmds, err
	}
	for _, c := range cmds {
		if reservedRef(c.Name) {
			c.refuse(reasonForbidden, msgReservedRef)
		}
	}
	return slices.DeleteFunc(slices.Clone(cmds), func(c *command) bool { return c.Result != "" }), nil
}
