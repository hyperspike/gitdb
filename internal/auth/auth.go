package auth

import (
	"context"
	"encoding/hex"
	"errors"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jonboulle/clockwork"
)

// Role is a principal's role on a repo, ordered: a higher role includes the lower ones.
type Role int

// Roles (design §11.3).
const (
	NoAccess Role = iota
	Read
	Write
	Admin
)

// ParseRole parses "read", "write" or "admin"; anything else is NoAccess.
func ParseRole(s string) Role {
	switch s {
	case "read":
		return Read
	case "write":
		return Write
	case "admin":
		return Admin
	}
	return NoAccess
}

func (r Role) String() string { return [...]string{"none", "read", "write", "admin"}[r] }

// Scope narrows what a credential may do (design §11.3).
type Scope struct {
	Repos       []int64  `json:"repos,omitempty"`
	MaxRole     string   `json:"max_role,omitempty"`
	RefPatterns []string `json:"ref_patterns,omitempty"`
}

// Principal is an authenticated caller.
type Principal struct {
	ID           int64
	Kind         string // user or service
	CredentialID int64  // 0 when there is no credentials row
	Method       string // ref_log.auth_method: token, ssh_key, ssh_cert, ...
	Scope        Scope
	ExpiresAt    time.Time
	// OrgLimit, when set, confines the principal to one org's repos: an SSH certificate from
	// an org's own CA authenticates the user for that org only (design §11.5).
	OrgLimit int64
	// ActingFor is the user a service acts for on a public API call (M5.A3), 0 when none.
	// The call is authorized as both, and the user is recorded next to the principal.
	ActingFor int64
	// ActingForName is that user's login, as the call named them.
	ActingForName string
	// Subject is the sub claim of the JWT presented (issuer_token, federated), or
	// "ssh_ca:" and the CA's fingerprint for an SSH certificate, for an AuthzProvider to map;
	// empty for other credentials.
	Subject string
}

// Store is what auth reads from PostgreSQL.
type Store interface {
	// LookupCredential returns the live credential with this lookup key, or ok=false. Method
	// is set to the credential's kind ("token" or "ssh_key").
	LookupCredential(ctx context.Context, lookup []byte) (p Principal, ok bool, err error)
	// LookupSSHCA returns the trusted SSH CA with this key fingerprint, or ok=false.
	LookupSSHCA(ctx context.Context, fingerprint string) (ca SSHCA, ok bool, err error)
	// LookupCertUser returns the active user named name and whether a certificate with this
	// key ID or serial from the issuer is revoked; ok=false when there is no such user.
	LookupCertUser(ctx context.Context, issuer int64, name, keyID string, serial int64) (principal int64, revoked, ok bool, err error)
	// TouchCredential records use (at most hourly; the database enforces it too).
	TouchCredential(ctx context.Context, credentialID int64) error
	// EffectiveRole runs gitdb_effective_role under the repo's org context.
	EffectiveRole(ctx context.Context, org, repo int64, p *Principal) (Role, error)
}

// ErrUnauthenticated means credentials were presented and are wrong, unknown, revoked or
// expired. The HTTP answer is 401.
var ErrUnauthenticated = errors.New("auth: invalid credentials")

// ErrRateLimited means too many authentication failures came from this address or with this
// credential prefix (design §11.4). The HTTP answer is 429.
var ErrRateLimited = errors.New("auth: too many failed attempts, try again later")

// Credentials extracts the presented secret: HTTP Basic (the password; the username is
// ignored) or Bearer. ok is false when none was presented.
func Credentials(r *http.Request) (secret string, ok bool) {
	if _, pw, ok := r.BasicAuth(); ok {
		return pw, pw != ""
	}
	if h := r.Header.Get("Authorization"); len(h) > 7 && strings.EqualFold(h[:7], "bearer ") {
		return strings.TrimSpace(h[7:]), true
	}
	return "", false
}

// Authenticator turns credentials into principals, caching lookups for the TTL (design §11.4).
type Authenticator struct {
	store Store
	ttl   time.Duration
	clock clockwork.Clock

	limiter *FailureLimiter
	fed     *Federation

	mu       sync.Mutex
	cache    map[string]authEntry
	cas      map[string]caEntry
	issuers  map[string]issuerEntry
	policies map[int64]policyEntry
	touched  map[int64]time.Time

	// Token cache hits and misses, for the identity dashboard.
	hits, misses atomic.Int64
}

// CacheStats reports token-cache hits and misses so far.
func (a *Authenticator) CacheStats() (hits, misses int64) { return a.hits.Load(), a.misses.Load() }

type authEntry struct {
	p   *Principal // nil caches a failed lookup
	exp time.Time
}

// NewAuthenticator returns an Authenticator caching for ttl (authz_cache_ttl).
func NewAuthenticator(s Store, ttl time.Duration, clock clockwork.Clock) *Authenticator {
	return &Authenticator{store: s, ttl: ttl, clock: clock, cache: map[string]authEntry{}, cas: map[string]caEntry{},
		issuers: map[string]issuerEntry{}, policies: map[int64]policyEntry{}, touched: map[int64]time.Time{}}
}

// SetLimiter rate-limits authentication failures; nil turns limiting off.
func (a *Authenticator) SetLimiter(l *FailureLimiter) { a.limiter = l }

// Limiter returns the failure limiter, possibly nil (which never blocks).
func (a *Authenticator) Limiter() *FailureLimiter { return a.limiter }

// AuthenticateFrom is Authenticate for a client at addr, with failures rate-limited per
// address and per secret prefix. A blocked caller gets ErrRateLimited before any lookup.
func (a *Authenticator) AuthenticateFrom(ctx context.Context, secret, addr string) (*Principal, error) {
	keys := []string{AddrKey(addr), SecretKey(secret)}
	if a.limiter.Blocked(keys...) {
		return nil, ErrRateLimited
	}
	p, err := a.Authenticate(ctx, secret)
	if errors.Is(err, ErrUnauthenticated) {
		a.limiter.Failed(keys...)
	}
	return p, err
}

// Authenticate checks a token or, with federation on, a federated JWT. A malformed token never
// reaches the database.
func (a *Authenticator) Authenticate(ctx context.Context, secret string) (*Principal, error) {
	if LooksLikeJWT(secret) {
		return a.authenticateJWT(ctx, secret)
	}
	kind, err := ParseToken(secret)
	if err != nil {
		return nil, ErrUnauthenticated
	}
	lookup := Lookup(secret)
	key := hex.EncodeToString(lookup)
	now := a.clock.Now()
	a.mu.Lock()
	e, hit := a.cache[key]
	a.mu.Unlock()
	if !hit || now.After(e.exp) {
		a.misses.Add(1)
		var err error
		if e, err = a.lookup(ctx, lookup, "token", now); err != nil {
			return nil, err
		}
		if kind == Session && e.p != nil {
			e.p.Method = "oidc_session" // a gitdb login session, as ref_log records it
		}
		a.store1(key, e, now)
	} else {
		a.hits.Add(1)
	}
	return a.use(ctx, e, now)
}

// lookup reads a credential of kind (token or ssh_key) into a cache entry. A credential of the
// other kind is treated as unknown, so an SSH key's fingerprint can't stand in for a token.
func (a *Authenticator) lookup(ctx context.Context, lookup []byte, kind string, now time.Time) (authEntry, error) {
	p, ok, err := a.store.LookupCredential(ctx, lookup)
	if err != nil {
		return authEntry{}, err
	}
	if !ok || (p.Method != "" && p.Method != kind) {
		return authEntry{exp: now.Add(a.ttl)}, nil
	}
	p.Method = kind
	return authEntry{p: &p, exp: now.Add(a.ttl)}, nil
}

func (a *Authenticator) store1(key string, e authEntry, now time.Time) {
	a.mu.Lock()
	a.prune(now)
	a.cache[key] = e
	a.mu.Unlock()
}

// use returns a copy of a cached principal, or ErrUnauthenticated for a cached miss or an
// expired credential.
func (a *Authenticator) use(ctx context.Context, e authEntry, now time.Time) (*Principal, error) {
	if e.p == nil || (!e.p.ExpiresAt.IsZero() && now.After(e.p.ExpiresAt)) {
		return nil, ErrUnauthenticated
	}
	if e.p.CredentialID != 0 {
		a.touch(ctx, e.p.CredentialID, now)
	}
	p := *e.p
	return &p, nil
}

func (a *Authenticator) touch(ctx context.Context, id int64, now time.Time) {
	a.mu.Lock()
	last := a.touched[id]
	due := now.Sub(last) >= time.Hour
	if due {
		a.touched[id] = now
	}
	a.mu.Unlock()
	if due {
		// Best effort: a failure only delays last_used_at.
		_ = a.store.TouchCredential(context.WithoutCancel(ctx), id)
	}
}

// prune drops expired entries once the cache grows; called with mu held.
func (a *Authenticator) prune(now time.Time) {
	if len(a.cache) < 10000 {
		return
	}
	for k, e := range a.cache {
		if now.After(e.exp) {
			delete(a.cache, k)
		}
	}
}

// Authorizer caches effective roles per (principal, credential, repo) for the TTL. Pushes are
// re-checked inside the commit transaction anyway (design §4.1), so the TTL only bounds reads
// and admission.
type Authorizer struct {
	store Store
	ttl   time.Duration
	clock clockwork.Clock

	mu    sync.Mutex
	cache map[[3]int64]roleEntry

	hits, misses atomic.Int64
}

// CacheStats reports role-cache hits and misses so far.
func (z *Authorizer) CacheStats() (hits, misses int64) { return z.hits.Load(), z.misses.Load() }

type roleEntry struct {
	role Role
	exp  time.Time
}

// NewAuthorizer returns an Authorizer caching for ttl.
func NewAuthorizer(s Store, ttl time.Duration, clock clockwork.Clock) *Authorizer {
	return &Authorizer{store: s, ttl: ttl, clock: clock, cache: map[[3]int64]roleEntry{}}
}

// Role returns p's effective role on the repo. p is nil for an anonymous caller, who gets
// Read on public_read repos and nothing else.
func (z *Authorizer) Role(ctx context.Context, org, repo int64, publicRead bool, p *Principal) (Role, error) {
	if p == nil {
		if publicRead {
			return Read, nil
		}
		return NoAccess, nil
	}
	if p.OrgLimit != 0 && p.OrgLimit != org {
		return NoAccess, nil
	}
	key := [3]int64{p.ID, p.CredentialID, repo}
	now := z.clock.Now()
	z.mu.Lock()
	e, hit := z.cache[key]
	z.mu.Unlock()
	if hit && now.Before(e.exp) {
		z.hits.Add(1)
		return p.CapScope(repo, e.role), nil
	}
	z.misses.Add(1)
	role, err := z.store.EffectiveRole(ctx, org, repo, p)
	if err != nil {
		return NoAccess, err
	}
	z.mu.Lock()
	if len(z.cache) >= 10000 {
		for k, e := range z.cache {
			if now.After(e.exp) {
				delete(z.cache, k)
			}
		}
	}
	z.cache[key] = roleEntry{role: role, exp: now.Add(z.ttl)}
	z.mu.Unlock()
	return p.CapScope(repo, role), nil
}

// ScopedWithoutCredential reports a scope PostgreSQL can't see: a JWT's (a trust policy's, or a
// user token's gitdb_scope) narrowing it as gitdb.actor_unscoped would refuse to administer
// with (repos, ref patterns, or a max role below admin). The admin API refuses such callers,
// since its definer functions only see credential rows' scopes.
func (p *Principal) ScopedWithoutCredential() bool {
	if p == nil || p.CredentialID != 0 {
		return false
	}
	s := p.Scope
	return len(s.Repos) > 0 || len(s.RefPatterns) > 0 || (s.MaxRole != "" && ParseRole(s.MaxRole) < Admin)
}

// CapScope narrows role by the principal's scope when PostgreSQL couldn't: a principal with no
// credentials row (a federated JWT's trust policy) carries its scope here. A credential's scope
// is applied by gitdb_effective_role itself.
func (p *Principal) CapScope(repo int64, role Role) Role {
	if p == nil || p.CredentialID != 0 {
		return role
	}
	if len(p.Scope.Repos) > 0 && !slices.Contains(p.Scope.Repos, repo) {
		return NoAccess
	}
	if p.Scope.MaxRole != "" {
		role = min(role, ParseRole(p.Scope.MaxRole))
	}
	return role
}
