// Package adminapi is the /api/v1 admin API the routers serve (design §11.4, M1.I3): orgs,
// repos with replica allocation, users, service accounts, tokens and grants. Authority is
// checked twice: here, to answer early, and inside PostgreSQL's SECURITY DEFINER functions,
// which are what actually enforce it and write audit_log.
package adminapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"regexp"
	"strconv"
	"sync"
	"time"

	"github.com/jonboulle/clockwork"

	"github.com/hyperspike/gitdb/internal/auth"
	"github.com/hyperspike/gitdb/internal/keys"
	"github.com/hyperspike/gitdb/internal/placement"
	"github.com/hyperspike/gitdb/internal/transport"
)

// Errors a Store returns, mapped to HTTP statuses.
var (
	ErrForbidden = errors.New("not allowed")      // 403
	ErrNotFound  = errors.New("not found")        // 404
	ErrConflict  = errors.New("already exists")   // 409
	ErrState     = errors.New("conflict")         // 409: not in a state that allows it
	ErrInvalid   = errors.New("invalid request")  // 400
	ErrNoNodes   = errors.New("not enough nodes") // 503
)

// Org is an org as the API shows it.
type Org struct {
	ID                     int64  `json:"id"`
	Name                   string `json:"name"`
	DefaultProtectionLevel string `json:"default_protection_level"`
}

// Repo is a repo as the API shows it.
type Repo struct {
	ID              int64  `json:"id"`
	Path            string `json:"path"`
	PublicRead      bool   `json:"public_read"`
	ProtectionLevel string `json:"protection_level"`
	Generation      int64  `json:"generation"`
	// Wiki is the repo's wiki's path; WikiOf, on a wiki, its repo's id (M6.A1).
	Wiki   string `json:"wiki,omitempty"`
	WikiOf int64  `json:"wiki_of,omitempty"`
}

// WikiSuffix ends a wiki's name: "<repo>.wiki" (M6.A1). A repo of that name made directly is
// an ordinary sibling (M5.M1), and keeps the repo from taking a wiki.
const WikiSuffix = ".wiki"

// Node is a storage node, for replica allocation.
type Node struct {
	ID           transport.NodeID
	State        string
	HeartbeatAge time.Duration // computed by PostgreSQL
	FreeBytes    int64
	Zone, Host   string // failure domains (design §7, "Placement")
}

// Placement returns the node as internal/placement sees it.
func (n Node) Placement() placement.Node {
	return placement.Node{ID: string(n.ID), Zone: n.Zone, Host: n.Host, Free: n.FreeBytes}
}

// Transfer is a pending move of a repo between orgs (M5.M1).
type Transfer struct {
	RepoID     int64      `json:"repo_id"`
	FromOrg    string     `json:"from_org"`
	ToOrg      string     `json:"to_org"`
	FromPath   string     `json:"from_path"`
	ToPath     string     `json:"to_path"`
	OfferedAt  time.Time  `json:"offered_at"`
	ExpiresAt  time.Time  `json:"expires_at"`
	AcceptedAt *time.Time `json:"accepted_at,omitempty"` // then the reconciler moves it
	LastError  string     `json:"last_error,omitempty"`
}

// DeletedRepo is a repo deleted within its org, as ListDeletedRepos lists it (M6.D1).
type DeletedRepo struct {
	ID int64 `json:"id"`
	// Path is the path it had when it was deleted.
	Path      string    `json:"path"`
	DeletedAt time.Time `json:"deleted_at"`
	// Restorable: its purge hasn't started and a healthy replica is left.
	Restorable bool `json:"restorable"`
}

// Store is the API's PostgreSQL side. actor carries the principal and credential of the caller.
type Store interface {
	OrgByName(ctx context.Context, name string) (Org, error)
	ListOrgs(ctx context.Context, actor *auth.Principal) ([]Org, error)
	CreateOrg(ctx context.Context, actor *auth.Principal, name, level string) (int64, error)
	PrincipalID(ctx context.Context, actor *auth.Principal, name string) (int64, error)
	CreateUser(ctx context.Context, actor *auth.Principal, name string, siteAdmin bool) (int64, error)
	// ErasePrincipal erases principal id for good (design §11.10). Site admins only.
	ErasePrincipal(ctx context.Context, actor *auth.Principal, id int64) error
	// EraseOrg starts erasing the org named org and returns its id. Site admins only.
	EraseOrg(ctx context.Context, actor *auth.Principal, org string) (int64, error)
	// CreateRestorePoint names the current WAL location (pg_create_restore_point) and
	// returns it with WAL archiving's state. Site admins only.
	CreateRestorePoint(ctx context.Context, actor *auth.Principal, name string) (RestorePoint, error)
	// WALArchive says how far WAL archiving has got. Site admins only.
	WALArchive(ctx context.Context, actor *auth.Principal) (WALArchive, error)
	// SetReadOnly turns gitdb's read-only on or off (0046); off clears only what source turned
	// on, unless force. Site admins only.
	SetReadOnly(ctx context.Context, actor *auth.Principal, on bool, reason, source string, force bool) (Instance, error)
	// Instance returns the read-only switch and the schema's version. Site admins only.
	Instance(ctx context.Context, actor *auth.Principal) (Instance, error)
	// GetUser returns the user with this login; ErrNotFound when there is none. Site admins.
	GetUser(ctx context.Context, actor *auth.Principal, name string) (User, error)
	CreateServiceAccount(ctx context.Context, actor *auth.Principal, org int64, name string) (int64, error)
	// SetActAs lets service account name (org/name) act for users on the public API, or stops
	// it (M5.A3). Site admins only.
	SetActAs(ctx context.Context, actor *auth.Principal, name string, enabled bool) (int64, error)
	// SetServiceSiteAdmin makes service account name (org/name) a site admin, or stops it;
	// refusing to stop the last active site admin (ErrState). Site admins only.
	SetServiceSiteAdmin(ctx context.Context, actor *auth.Principal, name string, enabled bool) (int64, error)
	// RenameRepo renames repo within org to path; the old path redirects for redirect (M5.M1).
	RenameRepo(ctx context.Context, actor *auth.Principal, org, repo int64, path string, redirect time.Duration) error
	// OfferTransfer offers repo, in org, to the org toPath names, as toPath, for ttl; the repo
	// is frozen meanwhile. AcceptTransfer accepts it in the receiving org; CancelTransfer
	// withdraws or declines it from either. ListTransfers lists org's, either way (M5.M1).
	OfferTransfer(ctx context.Context, actor *auth.Principal, org, repo int64, toPath string, ttl time.Duration) error
	AcceptTransfer(ctx context.Context, actor *auth.Principal, org, repo int64) error
	CancelTransfer(ctx context.Context, actor *auth.Principal, org, repo int64) error
	ListTransfers(ctx context.Context, actor *auth.Principal, org int64) ([]Transfer, error)
	CreateToken(ctx context.Context, actor *auth.Principal, principal int64, lookup []byte, expires time.Time, scope json.RawMessage, desc string) (int64, error)
	RevokeToken(ctx context.Context, actor *auth.Principal, credential int64) error
	CreateGrant(ctx context.Context, actor *auth.Principal, org, principal int64, repo *int64, role string) (int64, error)
	DeleteGrant(ctx context.Context, actor *auth.Principal, org, grant int64) error
	ListNodes(ctx context.Context) ([]Node, error)
	CreateRepo(ctx context.Context, actor *auth.Principal, org int64, path string, public, wiki bool, nodes []transport.NodeID) (int64, int64, error)
	// SetOrgSigningMode sets org's signing_mode ("" for the nodes'); org admins (M6.G1).
	SetOrgSigningMode(ctx context.Context, actor *auth.Principal, org int64, mode string) error
	// SetOrgSigningFormat sets org's signing_format ("" for the nodes'); org admins.
	SetOrgSigningFormat(ctx context.Context, actor *auth.Principal, org int64, format string) error
	// AuthorizeSigningKey checks, and audits, that actor may rotate org's signing key (0:
	// the instance key, site admins).
	AuthorizeSigningKey(ctx context.Context, actor *auth.Principal, org int64) error
	// DeleteRepo soft-deletes repo; its replicas are purged after delete_grace, or at once
	// with now. RestoreRepo brings a deleted repo back at path (empty: its old one) and
	// returns the path; ListDeletedRepos lists org's deleted repos (M6.D1).
	DeleteRepo(ctx context.Context, actor *auth.Principal, org, repo int64, now bool) error
	RestoreRepo(ctx context.Context, actor *auth.Principal, org, repo int64, path string) (string, error)
	ListDeletedRepos(ctx context.Context, actor *auth.Principal, org int64) ([]DeletedRepo, error)
	ListRepos(ctx context.Context, actor *auth.Principal, org int64) ([]Repo, error)
	RepoByPath(ctx context.Context, org int64, path string) (Repo, error)
	// GetRepo returns the repo with id (or, when id is 0, path) in org if actor can see it, as
	// ListRepos would list it; ErrNotFound otherwise.
	GetRepo(ctx context.Context, actor *auth.Principal, org, id int64, path string) (Repo, error)
	// RepoOrg returns the org of a live repo, or ErrNotFound.
	RepoOrg(ctx context.Context, id int64) (int64, error)
	SetProtection(ctx context.Context, actor *auth.Principal, org, repo int64, level string) (string, error)
	SSHStore
	LoginStore
	ProtectionStore
	ForkStore
	ListMembers(ctx context.Context, actor *auth.Principal, org int64) ([]Member, error)
	AddMember(ctx context.Context, actor *auth.Principal, org, principal int64) error
	RemoveMember(ctx context.Context, actor *auth.Principal, org, principal int64) error
	RefRuleStore
	FederationStore
}

// Member is an org member as the API shows it. Source says how they joined: personal (their
// own org), manual, grant, team or idp.
type Member struct {
	Name      string    `json:"name"`
	Source    string    `json:"source"`
	CreatedAt time.Time `json:"created_at"`
}

// Nodes creates repos on storage nodes; *transport.Registry satisfies it.
type Nodes interface {
	Get(id transport.NodeID) (transport.NodeClient, error)
}

// Config configures the API.
type Config struct {
	Store        Store
	Nodes        Nodes
	Auth         *auth.Authenticator
	Clock        clockwork.Clock
	Log          *slog.Logger
	Replication  int           // replication_factor
	HeartbeatTTL time.Duration // nodes with an older heartbeat aren't allocated
	// MaxTokenTTL caps a token's lifetime; 0 means a year.
	MaxTokenTTL time.Duration
	RPCTimeout  time.Duration
	// SessionTTL is how long a gitdb login session lasts (session_ttl); 0 means 12h.
	SessionTTL time.Duration
	// Signer lists the signing keys' public halves (ListSigningKeys, M6.G1); nil lists none.
	Signer keys.Signer
	// ReadOnly says whether gitdb is read-only (0046) and why; nil is never. While it is, the
	// API's writes are refused but for those in readOnlyAllowed.
	ReadOnly func(ctx context.Context) (string, bool)
	// SchemaVersion is the schema this build knows (store.SchemaVersion), for GetVersion.
	SchemaVersion int32
}

// API serves /api/v1.
type API struct {
	cfg Config
	mux *http.ServeMux
	// pgpKeys caches the signing keys' certified OpenPGP form, by name/version/uid: the same
	// bytes every time (Ed25519 is deterministic), but a Transit call to make.
	pgpKeys sync.Map
}

// New returns the API handler.
func New(cfg Config) *API {
	if cfg.MaxTokenTTL <= 0 {
		cfg.MaxTokenTTL = 365 * 24 * time.Hour
	}
	if cfg.Replication <= 0 {
		cfg.Replication = 3
	}
	if cfg.SessionTTL <= 0 {
		cfg.SessionTTL = 12 * time.Hour
	}
	if cfg.RPCTimeout <= 0 {
		cfg.RPCTimeout = 10 * time.Second
	}
	a := &API{cfg: cfg, mux: http.NewServeMux()}
	h := func(pattern string, f func(*request) (any, error)) { a.mux.Handle(pattern, a.wrap(f)) }
	a.mux.HandleFunc("GET /api/v1/login", a.loginInfo)
	a.mux.HandleFunc("POST /api/v1/sessions", a.createSession)
	h("GET /api/v1/whoami", a.whoami)
	h("POST /api/v1/identities", a.linkIdentity)
	h("DELETE /api/v1/identities", a.unlinkIdentity)
	h("GET /api/v1/orgs/{org}/teams", a.listTeams)
	h("POST /api/v1/orgs/{org}/teams", a.createTeam)
	h("PUT /api/v1/orgs/{org}/teams/{team}/members/{name}", a.setTeamMember)
	h("DELETE /api/v1/orgs/{org}/teams/{team}/members/{name}", a.setTeamMember)
	h("GET /api/v1/orgs", a.listOrgs)
	h("POST /api/v1/orgs", a.createOrg)
	h("POST /api/v1/users", a.createUser)
	h("GET /api/v1/users/{name}", a.getUser)
	h("POST /api/v1/tokens", a.createToken)
	h("DELETE /api/v1/tokens/{id}", a.revokeToken)
	h("POST /api/v1/ssh-keys", a.addSSHKey)
	h("GET /api/v1/ssh-keys", a.listSSHKeys)
	h("DELETE /api/v1/ssh-keys/{id}", a.revokeToken) // a key is a credential: revoked the same way
	h("POST /api/v1/issuers", a.addIssuer)
	h("POST /api/v1/issuers/{id}/revocations", a.revokeSSHCert)
	h("GET /api/v1/issuers", a.listIssuers)
	h("PATCH /api/v1/issuers/{id}", a.setIssuerFetch)
	h("DELETE /api/v1/issuers/{id}", a.disableIssuer)
	h("POST /api/v1/orgs/{org}/trust-policies", a.addTrustPolicy)
	h("GET /api/v1/orgs/{org}/trust-policies", a.listTrustPolicies)
	h("DELETE /api/v1/orgs/{org}/trust-policies/{id}", a.disableTrustPolicy)
	h("GET /api/v1/orgs/{org}/repos", a.listRepos)
	h("POST /api/v1/orgs/{org}/repos", a.createRepo)
	h("DELETE /api/v1/orgs/{org}/repos/{repo}", a.deleteRepo)
	h("GET /api/v1/orgs/{org}/deleted-repos", a.listDeletedRepos)
	h("POST /api/v1/orgs/{org}/deleted-repos/{id}/restore", a.restoreRepo)
	h("PUT /api/v1/orgs/{org}/repos/{repo}/protection", a.setProtection)
	h("PUT /api/v1/orgs/{org}/protection-default", a.setOrgProtectionDefault)
	h("POST /api/v1/orgs/{org}/repos/{repo}/forks", a.createFork)
	h("POST /api/v1/orgs/{org}/repos/{repo}/detach", a.detachFork)
	h("POST /api/v1/orgs/{org}/repos/{repo}/rename", a.renameRepo)
	h("POST /api/v1/orgs/{org}/repos/{repo}/transfer", a.offerTransfer)
	h("GET /api/v1/orgs/{org}/transfers", a.listTransfers)
	h("POST /api/v1/orgs/{org}/transfers/{id}/accept", a.acceptTransfer)
	h("DELETE /api/v1/orgs/{org}/transfers/{id}", a.cancelTransfer)
	h("PUT /api/v1/orgs/{org}/repos/{repo}/write-quorum", a.setWriteQuorum)
	h("POST /api/v1/orgs/{org}/repos/{repo}/bypass-approvals", a.createBypassApproval)
	h("GET /api/v1/orgs/{org}/secret-findings", a.listSecretFindings)
	h("POST /api/v1/orgs/{org}/secret-findings/{id}/resolve", a.resolveSecretFinding)
	h("POST /api/v1/orgs/{org}/service-accounts", a.createServiceAccount)
	h("PUT /api/v1/orgs/{org}/service-accounts/{name}/act-as", a.setActAs)
	h("PUT /api/v1/orgs/{org}/service-accounts/{name}/site-admin", a.setServiceSiteAdmin)
	h("POST /api/v1/orgs/{org}/grants", a.createGrant)
	h("GET /api/v1/orgs/{org}/members", a.listMembers)
	h("PUT /api/v1/orgs/{org}/members/{name}", a.addMember)
	h("DELETE /api/v1/orgs/{org}/members/{name}", a.removeMember)
	h("DELETE /api/v1/orgs/{org}/membership", a.leave)
	h("DELETE /api/v1/orgs/{org}/grants/{id}", a.deleteGrant)
	h("POST /api/v1/orgs/{org}/ref-rules", a.createRefRule)
	h("GET /api/v1/orgs/{org}/ref-rules", a.listRefRules)
	h("DELETE /api/v1/orgs/{org}/ref-rules/{id}", a.deleteRefRule)
	return a
}

func (a *API) ServeHTTP(w http.ResponseWriter, r *http.Request) { a.mux.ServeHTTP(w, r) }

type request struct {
	*http.Request
	ctx   context.Context
	actor *auth.Principal
}

type httpError struct {
	status int
	msg    string
}

func (e *httpError) Error() string { return e.msg }

func bad(format string, args ...any) error {
	return &httpError{http.StatusBadRequest, fmt.Sprintf(format, args...)}
}

func (a *API) wrap(f func(*request) (any, error)) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if reason, ro := a.readOnly(r.Context()); ro && !readOnlyAllowedHTTP(r) {
			w.Header().Set("Retry-After", "60")
			writeErr(w, http.StatusServiceUnavailable, ReadOnlyMessage(reason))
			return
		}
		secret, ok := auth.Credentials(r)
		if !ok {
			w.Header().Set("WWW-Authenticate", `Bearer realm="gitdb"`)
			writeErr(w, http.StatusUnauthorized, "authentication required")
			return
		}
		p, err := a.cfg.Auth.AuthenticateFrom(r.Context(), secret, r.RemoteAddr)
		if errors.Is(err, auth.ErrRateLimited) {
			w.Header().Set("Retry-After", "60")
			writeErr(w, http.StatusTooManyRequests, err.Error())
			return
		}
		if errors.Is(err, auth.ErrIssuerUnavailable) {
			writeErr(w, http.StatusServiceUnavailable, "token issuer unreachable, retry later")
			return
		}
		if errors.Is(err, auth.ErrUnauthenticated) {
			w.Header().Set("WWW-Authenticate", `Bearer realm="gitdb"`)
			writeErr(w, http.StatusUnauthorized, "invalid credentials")
			return
		}
		if err != nil {
			a.cfg.Log.ErrorContext(r.Context(), "admin api: authenticate", "err", err)
			writeErr(w, http.StatusInternalServerError, "internal error")
			return
		}
		if p.ScopedWithoutCredential() && r.Pattern != "GET /api/v1/whoami" {
			writeErr(w, http.StatusForbidden, "a scoped credential cannot administer")
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
		out, err := f(&request{Request: r, ctx: r.Context(), actor: p})
		if err != nil {
			status, msg := statusOf(err)
			if status == http.StatusInternalServerError {
				a.cfg.Log.ErrorContext(r.Context(), "admin api", "method", r.Method, "route", r.Pattern, "err", err)
			}
			writeErr(w, status, msg)
			return
		}
		status := http.StatusOK
		if r.Method == http.MethodPost {
			status = http.StatusCreated
		}
		if out == nil {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(out)
	})
}

func statusOf(err error) (int, string) {
	var he *httpError
	switch {
	case errors.As(err, &he):
		return he.status, he.msg
	case errors.Is(err, ErrForbidden):
		return http.StatusForbidden, err.Error()
	case errors.Is(err, ErrNotFound):
		return http.StatusNotFound, err.Error()
	case errors.Is(err, ErrConflict), errors.Is(err, ErrState):
		return http.StatusConflict, err.Error()
	case errors.Is(err, ErrInvalid):
		return http.StatusBadRequest, err.Error()
	case errors.Is(err, ErrNoNodes):
		return http.StatusServiceUnavailable, err.Error()
	}
	return http.StatusInternalServerError, "internal error"
}

func writeErr(w http.ResponseWriter, status int, msg string) {
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": msg})
}

func decode(r *request, v any) error {
	d := json.NewDecoder(r.Body)
	d.DisallowUnknownFields()
	if err := d.Decode(v); err != nil {
		return bad("bad JSON body: %v", err)
	}
	return nil
}

// name is an org, repo or service-account name: the same rule as the git path segments.
var name = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,99}$`)

func checkName(kind, s string) error {
	if !name.MatchString(s) || s != "" && (s[len(s)-1] == '.' || len(s) > 4 && s[len(s)-4:] == ".git") || containsDots(s) {
		return bad("invalid %s name %q: lowercase letters, digits, '.', '_' and '-', not ending in .git", kind, s)
	}
	return nil
}

func containsDots(s string) bool {
	for i := 1; i < len(s); i++ {
		if s[i] == '.' && s[i-1] == '.' {
			return true
		}
	}
	return false
}

func (a *API) org(r *request) (Org, error) {
	o, err := a.cfg.Store.OrgByName(r.ctx, r.PathValue("org"))
	return o, err
}

func (a *API) whoami(r *request) (any, error) {
	return map[string]any{"principal": r.actor.ID, "kind": r.actor.Kind, "credential": r.actor.CredentialID}, nil
}

func (a *API) listOrgs(r *request) (any, error) {
	return a.ListOrgs(r.ctx, r.actor)
}

func (a *API) createOrg(r *request) (any, error) {
	var in struct {
		Name                   string `json:"name"`
		DefaultProtectionLevel string `json:"default_protection_level"`
	}
	if err := decode(r, &in); err != nil {
		return nil, err
	}
	return a.CreateOrg(r.ctx, r.actor, in.Name, in.DefaultProtectionLevel)
}

func (a *API) createUser(r *request) (any, error) {
	var in struct {
		Name      string `json:"name"`
		SiteAdmin bool   `json:"site_admin"`
	}
	if err := decode(r, &in); err != nil {
		return nil, err
	}
	u, err := a.CreateUser(r.ctx, r.actor, in.Name, in.SiteAdmin)
	if err != nil {
		return nil, err
	}
	return map[string]any{"id": u.ID, "name": u.Name}, nil
}

// User is a user as GET /api/v1/users/{name} shows it.
type User struct {
	ID        int64  `json:"id"`
	Name      string `json:"name"`
	SiteAdmin bool   `json:"site_admin,omitempty"`
	Disabled  bool   `json:"disabled,omitempty"`
}

func (a *API) getUser(r *request) (any, error) {
	return a.GetUser(r.ctx, r.actor, r.PathValue("name"))
}

func (a *API) createServiceAccount(r *request) (any, error) {
	o, err := a.org(r)
	if err != nil {
		return nil, err
	}
	var in struct {
		Name string `json:"name"`
	}
	if err := decode(r, &in); err != nil {
		return nil, err
	}
	if err := checkName("service account", in.Name); err != nil {
		return nil, err
	}
	id, err := a.cfg.Store.CreateServiceAccount(r.ctx, r.actor, o.ID, in.Name)
	if err != nil {
		return nil, err
	}
	return map[string]any{"id": id, "name": o.Name + "/" + in.Name}, nil
}

func (a *API) setActAs(r *request) (any, error) {
	o, err := a.org(r)
	if err != nil {
		return nil, err
	}
	var in struct {
		Enabled bool `json:"enabled"`
	}
	if err := decode(r, &in); err != nil {
		return nil, err
	}
	name := o.Name + "/" + r.PathValue("name")
	id, err := a.cfg.Store.SetActAs(r.ctx, r.actor, name, in.Enabled)
	if err != nil {
		return nil, err
	}
	return map[string]any{"id": id, "name": name, "act_as": in.Enabled}, nil
}

func (a *API) setServiceSiteAdmin(r *request) (any, error) {
	o, err := a.org(r)
	if err != nil {
		return nil, err
	}
	var in struct {
		Enabled bool `json:"enabled"`
	}
	if err := decode(r, &in); err != nil {
		return nil, err
	}
	name := o.Name + "/" + r.PathValue("name")
	id, err := a.cfg.Store.SetServiceSiteAdmin(r.ctx, r.actor, name, in.Enabled)
	if err != nil {
		return nil, err
	}
	return map[string]any{"id": id, "name": name, "site_admin": in.Enabled}, nil
}

// tokenScope is a credential's scope (design §11.2).
type tokenScope struct {
	Repos       []int64  `json:"repos,omitempty"`
	MaxRole     string   `json:"max_role,omitempty"`
	RefPatterns []string `json:"ref_patterns,omitempty"`
}

func (a *API) createToken(r *request) (any, error) {
	var in struct {
		Principal   string      `json:"principal"` // name; empty means the caller
		ExpiresIn   string      `json:"expires_in"`
		Scope       *tokenScope `json:"scope"`
		Description string      `json:"description"`
	}
	if err := decode(r, &in); err != nil {
		return nil, err
	}
	ttl := 90 * 24 * time.Hour
	if in.ExpiresIn != "" {
		d, err := time.ParseDuration(in.ExpiresIn)
		if err != nil || d <= 0 {
			return nil, bad("bad expires_in %q", in.ExpiresIn)
		}
		ttl = d
	}
	if ttl > a.cfg.MaxTokenTTL {
		return nil, bad("expires_in exceeds the maximum of %v", a.cfg.MaxTokenTTL)
	}
	principal := r.actor.ID
	kind := auth.Personal
	if in.Principal != "" {
		id, err := a.cfg.Store.PrincipalID(r.ctx, r.actor, in.Principal)
		if err != nil {
			return nil, err
		}
		principal = id
		if containsSlash(in.Principal) {
			kind = auth.Service
		}
	} else if r.actor.Kind == "service" {
		kind = auth.Service
	}
	scope, err := scopeJSON(in.Scope)
	if err != nil {
		return nil, err
	}
	tok, lookup, err := auth.NewToken(kind)
	if err != nil {
		return nil, err
	}
	expires := a.cfg.Clock.Now().Add(ttl)
	id, err := a.cfg.Store.CreateToken(r.ctx, r.actor, principal, lookup, expires, scope, in.Description)
	if err != nil {
		return nil, err
	}
	return map[string]any{"id": id, "token": tok, "expires_at": expires.UTC().Format(time.RFC3339)}, nil
}

func containsSlash(s string) bool {
	for _, c := range s {
		if c == '/' {
			return true
		}
	}
	return false
}

func pathID(r *request, key string) (int64, error) {
	id, err := strconv.ParseInt(r.PathValue(key), 10, 64)
	if err != nil || id <= 0 {
		return 0, bad("bad %s %q", key, r.PathValue(key))
	}
	return id, nil
}

func (a *API) revokeToken(r *request) (any, error) {
	id, err := pathID(r, "id")
	if err != nil {
		return nil, err
	}
	return nil, a.cfg.Store.RevokeToken(r.ctx, r.actor, id)
}

func (a *API) createGrant(r *request) (any, error) {
	o, err := a.org(r)
	if err != nil {
		return nil, err
	}
	var in struct {
		Principal string `json:"principal"`
		Team      string `json:"team"` // instead of principal
		Repo      string `json:"repo"` // name within the org; empty for an org grant
		Role      string `json:"role"`
	}
	if err := decode(r, &in); err != nil {
		return nil, err
	}
	if auth.ParseRole(in.Role) == auth.NoAccess {
		return nil, bad("role must be read, write or admin")
	}
	if (in.Principal == "") == (in.Team == "") {
		return nil, bad("want one of principal and team")
	}
	var pid int64
	if in.Principal != "" {
		if pid, err = a.cfg.Store.PrincipalID(r.ctx, r.actor, in.Principal); err != nil {
			return nil, err
		}
	}
	var repo *int64
	if in.Repo != "" {
		rp, err := a.cfg.Store.RepoByPath(r.ctx, o.ID, o.Name+"/"+in.Repo)
		if err != nil {
			return nil, err
		}
		repo = &rp.ID
	}
	var id int64
	if in.Team != "" {
		id, err = a.cfg.Store.CreateTeamGrant(r.ctx, r.actor, o.ID, in.Team, repo, in.Role)
	} else {
		id, err = a.cfg.Store.CreateGrant(r.ctx, r.actor, o.ID, pid, repo, in.Role)
	}
	if err != nil {
		return nil, err
	}
	return map[string]any{"id": id}, nil
}

func (a *API) deleteGrant(r *request) (any, error) {
	o, err := a.org(r)
	if err != nil {
		return nil, err
	}
	id, err := pathID(r, "id")
	if err != nil {
		return nil, err
	}
	return nil, a.cfg.Store.DeleteGrant(r.ctx, r.actor, o.ID, id)
}

func (a *API) listRepos(r *request) (any, error) {
	return a.ListRepos(r.ctx, r.actor, r.PathValue("org"))
}

func (a *API) createRepo(r *request) (any, error) {
	var in struct {
		Name       string `json:"name"`
		PublicRead bool   `json:"public_read"`
		WithWiki   bool   `json:"with_wiki"`
	}
	if err := decode(r, &in); err != nil {
		return nil, err
	}
	return a.CreateRepo(r.ctx, r.actor, r.PathValue("org"), in.Name, in.PublicRead, in.WithWiki)
}

func (a *API) createOnNode(ctx context.Context, n transport.NodeID, repo transport.RepoID) error {
	cl, err := a.cfg.Nodes.Get(n)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, a.cfg.RPCTimeout)
	defer cancel()
	return cl.CreateRepo(ctx, repo, "sha1", 0)
}

func (a *API) repo(r *request) (Org, Repo, error) {
	o, err := a.org(r)
	if err != nil {
		return o, Repo{}, err
	}
	rp, err := a.cfg.Store.RepoByPath(r.ctx, o.ID, o.Name+"/"+r.PathValue("repo"))
	return o, rp, err
}

// renameRepo renames a repo within its org (M5.M1). Its id stays, and the old name redirects
// for redirect_seconds, the forge's grace period (0: no redirect, at most a year).
func (a *API) renameRepo(r *request) (any, error) {
	o, rp, err := a.repo(r)
	if err != nil {
		return nil, err
	}
	var in struct {
		Name            string `json:"name"`
		RedirectSeconds int64  `json:"redirect_seconds"`
	}
	if err := decode(r, &in); err != nil {
		return nil, err
	}
	if in.RedirectSeconds < 0 || in.RedirectSeconds > 366*24*3600 {
		return nil, bad("redirect_seconds must be between 0 and a year")
	}
	if _, err := a.renameRepo1(r.ctx, r.actor, o, rp, in.Name, time.Duration(in.RedirectSeconds)*time.Second); err != nil {
		return nil, err
	}
	return map[string]any{"id": rp.ID, "path": o.Name + "/" + in.Name, "redirect_seconds": in.RedirectSeconds}, nil
}

// offerTransfer offers a repo to another org (M5.M1), as name (default its own), for
// expires_seconds (default 7 days, at most 30).
func (a *API) offerTransfer(r *request) (any, error) {
	o, rp, err := a.repo(r)
	if err != nil {
		return nil, err
	}
	var in struct {
		ToOrg          string `json:"to_org"`
		Name           string `json:"name"` // in the receiving org; default the repo's own
		ExpiresSeconds int64  `json:"expires_seconds"`
	}
	if err := decode(r, &in); err != nil {
		return nil, err
	}
	path, ttl, err := a.offer(r.ctx, r.actor, o, rp, in.ToOrg, in.Name, time.Duration(in.ExpiresSeconds)*time.Second)
	if err != nil {
		return nil, err
	}
	return map[string]any{"repo_id": rp.ID, "from_path": rp.Path, "to_path": path, "expires_seconds": int64(ttl / time.Second)}, nil
}

func (a *API) transferID(r *request) (Org, int64, error) {
	o, err := a.org(r)
	if err != nil {
		return o, 0, err
	}
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		return o, 0, bad("transfer id: the repo id")
	}
	return o, id, nil
}

func (a *API) listTransfers(r *request) (any, error) {
	o, err := a.org(r)
	if err != nil {
		return nil, err
	}
	ts, err := a.cfg.Store.ListTransfers(r.ctx, r.actor, o.ID)
	if ts == nil {
		ts = []Transfer{}
	}
	return ts, err
}

// acceptTransfer is the second approval, by an admin of the receiving org. The reconciler then
// re-wraps the repo's backup keys under this org's KEK and moves it.
func (a *API) acceptTransfer(r *request) (any, error) {
	o, id, err := a.transferID(r)
	if err != nil {
		return nil, err
	}
	if err := a.cfg.Store.AcceptTransfer(r.ctx, r.actor, o.ID, id); err != nil {
		return nil, err
	}
	return map[string]any{"repo_id": id, "accepted": true}, nil
}

// cancelTransfer withdraws (the repo's org) or declines (the receiving org) a transfer not yet
// accepted.
func (a *API) cancelTransfer(r *request) (any, error) {
	o, id, err := a.transferID(r)
	if err != nil {
		return nil, err
	}
	return nil, a.cfg.Store.CancelTransfer(r.ctx, r.actor, o.ID, id)
}

func (a *API) deleteRepo(r *request) (any, error) {
	o, rp, err := a.repo(r)
	if err != nil {
		return nil, err
	}
	return nil, a.cfg.Store.DeleteRepo(r.ctx, r.actor, o.ID, rp.ID, r.URL.Query().Get("now") == "true")
}

func (a *API) listDeletedRepos(r *request) (any, error) {
	out, err := a.ListDeletedRepos(r.ctx, r.actor, r.PathValue("org"))
	if out == nil {
		out = []DeletedRepo{}
	}
	return out, err
}

func (a *API) restoreRepo(r *request) (any, error) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		return nil, bad("deleted repo id: the repo's id")
	}
	var in struct {
		Name string `json:"name"` // default: the name it had
	}
	if err := decode(r, &in); err != nil {
		return nil, err
	}
	return a.RestoreRepo(r.ctx, r.actor, r.PathValue("org"), id, in.Name)
}

func (a *API) setProtection(r *request) (any, error) {
	o, rp, err := a.repo(r)
	if err != nil {
		return nil, err
	}
	var in struct {
		Level string `json:"level"`
	}
	if err := decode(r, &in); err != nil {
		return nil, err
	}
	res, err := a.cfg.Store.SetProtection(r.ctx, r.actor, o.ID, rp.ID, in.Level)
	if err != nil {
		return nil, err
	}
	return map[string]string{"status": res}, nil
}

func (a *API) listMembers(r *request) (any, error) {
	o, err := a.org(r)
	if err != nil {
		return nil, err
	}
	ms, err := a.cfg.Store.ListMembers(r.ctx, r.actor, o.ID)
	if ms == nil && err == nil {
		ms = []Member{}
	}
	return ms, err
}

func (a *API) member(r *request) (Org, int64, error) {
	o, err := a.org(r)
	if err != nil {
		return Org{}, 0, err
	}
	id, err := a.cfg.Store.PrincipalID(r.ctx, r.actor, r.PathValue("name"))
	return o, id, err
}

func (a *API) addMember(r *request) (any, error) {
	o, id, err := a.member(r)
	if err != nil {
		return nil, err
	}
	return nil, a.cfg.Store.AddMember(r.ctx, r.actor, o.ID, id)
}

func (a *API) removeMember(r *request) (any, error) {
	o, id, err := a.member(r)
	if err != nil {
		return nil, err
	}
	return nil, a.cfg.Store.RemoveMember(r.ctx, r.actor, o.ID, id)
}

// leave removes the caller from an org; it needs no admin.
func (a *API) leave(r *request) (any, error) {
	o, err := a.org(r)
	if err != nil {
		return nil, err
	}
	return nil, a.cfg.Store.RemoveMember(r.ctx, r.actor, o.ID, r.actor.ID)
}
