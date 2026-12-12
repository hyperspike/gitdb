package adminapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/hyperspike/gitdb/internal/auth"
)

// LoginIssuer is an issuer gitdb login can use.
type LoginIssuer struct {
	ID       int64  `json:"id"`
	Issuer   string `json:"issuer"`
	ClientID string `json:"client_id"`
}

// Session is what a login returns.
type Session struct {
	Token     string    `json:"token"`
	ExpiresAt time.Time `json:"expires_at"`
	User      string    `json:"user"`
}

// Team is a team as the API shows it.
type Team struct {
	ID       int64    `json:"id"`
	Name     string   `json:"name"`
	IDPGroup string   `json:"idp_group,omitempty"`
	Members  []string `json:"members"`
}

// LoginStore is the Store's login and team part (M3.O1).
type LoginStore interface {
	LoginIssuers(ctx context.Context) ([]LoginIssuer, error)
	// LoginSession maps (issuer, subject) to a user, creating it when the issuer
	// auto-provisions, syncs IdP teams from groups, and stores the session token.
	LoginSession(ctx context.Context, issuer int64, subject, username string, groups []string, lookup []byte, expires time.Time) (user string, err error)
	LinkIdentity(ctx context.Context, actor *auth.Principal, principal, issuer int64, subject string) error
	UnlinkIdentity(ctx context.Context, actor *auth.Principal, issuer int64, subject string) error
	CreateTeam(ctx context.Context, actor *auth.Principal, org int64, name, idpGroup string) (int64, error)
	ListTeams(ctx context.Context, actor *auth.Principal, org int64) ([]Team, error)
	SetTeamMember(ctx context.Context, actor *auth.Principal, org int64, team string, principal int64, member bool) error
	CreateTeamGrant(ctx context.Context, actor *auth.Principal, org int64, team string, repo *int64, role string) (int64, error)
}

// loginInfo tells gitdb login where to authenticate. It needs no credentials.
func (a *API) loginInfo(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	iss, err := a.cfg.Store.LoginIssuers(r.Context())
	if err != nil {
		a.cfg.Log.ErrorContext(r.Context(), "admin api: login issuers", "err", err)
		writeErr(w, http.StatusInternalServerError, "internal error")
		return
	}
	if iss == nil {
		iss = []LoginIssuer{}
	}
	_ = json.NewEncoder(w).Encode(iss)
}

// createSession exchanges an ID token from a login issuer for a gdb_ses_ token valid for
// session_ttl (design §11.2). It needs no other credentials: the ID token is the credential.
func (a *API) createSession(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	ctx := r.Context()
	var in struct {
		IDToken string `json:"id_token"`
	}
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10))
	d.DisallowUnknownFields()
	if err := d.Decode(&in); err != nil || in.IDToken == "" {
		writeErr(w, http.StatusBadRequest, "want {\"id_token\": ...}")
		return
	}
	lim := a.cfg.Auth.Limiter()
	keys := []string{auth.AddrKey(r.RemoteAddr), auth.SecretKey(in.IDToken)}
	if lim.Blocked(keys...) {
		w.Header().Set("Retry-After", "60")
		writeErr(w, http.StatusTooManyRequests, auth.ErrRateLimited.Error())
		return
	}
	iss, claims, err := a.cfg.Auth.VerifyJWT(ctx, in.IDToken)
	if err == nil && !iss.Login {
		err = auth.ErrUnauthenticated
	}
	switch {
	case errors.Is(err, auth.ErrUnauthenticated):
		lim.Failed(keys...)
		writeErr(w, http.StatusUnauthorized, "invalid ID token")
		return
	case errors.Is(err, auth.ErrIssuerUnavailable):
		writeErr(w, http.StatusServiceUnavailable, "identity provider unreachable, retry later")
		return
	case err != nil:
		a.cfg.Log.ErrorContext(ctx, "admin api: verify ID token", "err", err)
		writeErr(w, http.StatusInternalServerError, "internal error")
		return
	}
	tok, lookup, err := auth.NewToken(auth.Session)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "internal error")
		return
	}
	// The session outlives the ID token: session_ttl is what the IdP login buys (§11.2).
	expires := a.cfg.Clock.Now().Add(a.cfg.SessionTTL)
	user, err := a.cfg.Store.LoginSession(ctx, iss.ID, claimString(claims["sub"]), loginName(claims), claimStrings(claims["groups"]), lookup, expires)
	if err != nil {
		status, msg := statusOf(err)
		if status == http.StatusInternalServerError {
			a.cfg.Log.ErrorContext(ctx, "admin api: login session", "err", err)
		}
		writeErr(w, status, msg)
		return
	}
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(Session{Token: tok, ExpiresAt: expires.UTC(), User: user})
}

// loginName is the login to create for a new user: preferred_username, else the local part
// of email, lowercased.
func loginName(c auth.Claims) string {
	name := claimString(c["preferred_username"])
	if name == "" {
		name, _, _ = strings.Cut(claimString(c["email"]), "@")
	}
	return strings.ToLower(name)
}

func claimString(v any) string {
	s, _ := v.(string)
	return s
}

func claimStrings(v any) []string {
	switch x := v.(type) {
	case string:
		return []string{x}
	case []any:
		var out []string
		for _, e := range x {
			if s, ok := e.(string); ok {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
}

func (a *API) linkIdentity(r *request) (any, error) {
	var in struct {
		User    string `json:"user"`
		Issuer  int64  `json:"issuer"`
		Subject string `json:"subject"`
	}
	if err := decode(r, &in); err != nil {
		return nil, err
	}
	if in.User == "" || in.Subject == "" || in.Issuer <= 0 {
		return nil, bad("want user, issuer and subject")
	}
	pid, err := a.cfg.Store.PrincipalID(r.ctx, r.actor, in.User)
	if err != nil {
		return nil, err
	}
	return map[string]string{"status": "linked"}, a.cfg.Store.LinkIdentity(r.ctx, r.actor, pid, in.Issuer, in.Subject)
}

func (a *API) unlinkIdentity(r *request) (any, error) {
	var in struct {
		Issuer  int64  `json:"issuer"`
		Subject string `json:"subject"`
	}
	if err := decode(r, &in); err != nil {
		return nil, err
	}
	return nil, a.cfg.Store.UnlinkIdentity(r.ctx, r.actor, in.Issuer, in.Subject)
}

func (a *API) createTeam(r *request) (any, error) {
	o, err := a.org(r)
	if err != nil {
		return nil, err
	}
	var in struct {
		Name     string `json:"name"`
		IDPGroup string `json:"idp_group"`
	}
	if err := decode(r, &in); err != nil {
		return nil, err
	}
	if err := checkName("team", in.Name); err != nil {
		return nil, err
	}
	id, err := a.cfg.Store.CreateTeam(r.ctx, r.actor, o.ID, in.Name, in.IDPGroup)
	if err != nil {
		return nil, err
	}
	return map[string]any{"id": id}, nil
}

func (a *API) listTeams(r *request) (any, error) {
	o, err := a.org(r)
	if err != nil {
		return nil, err
	}
	out, err := a.cfg.Store.ListTeams(r.ctx, r.actor, o.ID)
	if out == nil {
		out = []Team{}
	}
	return out, err
}

func (a *API) setTeamMember(r *request) (any, error) {
	o, err := a.org(r)
	if err != nil {
		return nil, err
	}
	pid, err := a.cfg.Store.PrincipalID(r.ctx, r.actor, r.PathValue("name"))
	if err != nil {
		return nil, err
	}
	return nil, a.cfg.Store.SetTeamMember(r.ctx, r.actor, o.ID, r.PathValue("team"), pid, r.Method == http.MethodPut)
}
