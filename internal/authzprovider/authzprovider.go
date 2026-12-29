// Package authzprovider is the router's client of the forge's AuthzProviderService (M5.A1):
// authorization decided by an external provider instead of gitdb's grants, teams and ref
// rules.
//
// Answers are cached for the TTL the provider gives, capped by MaxTTL, keyed by everything
// the request names. An unreachable provider leaves cached answers in use until they expire;
// after that Check fails with ErrUnavailable, which callers report as retryable. Nothing ever
// fails open. Watch drops cached answers when the forge says membership, grants or protection
// changed; a broken watch drops everything on reconnect, since events may have been missed.
package authzprovider

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jonboulle/clockwork"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"

	authzv1 "github.com/hyperspike/gitdb/api/gen/gitdb/authz/v1"
)

// Op is an operation the provider decides.
type Op = authzv1.Op

// The operations (authz.proto).
const (
	Read      = authzv1.Op_OP_READ
	Write     = authzv1.Op_OP_WRITE
	ForcePush = authzv1.Op_OP_FORCE_PUSH
	DeleteRef = authzv1.Op_OP_DELETE_REF
	Admin     = authzv1.Op_OP_ADMIN
	Import    = authzv1.Op_OP_IMPORT
)

// ErrUnavailable means the provider couldn't answer and no cached answer is still valid.
var ErrUnavailable = errors.New("authzprovider: provider unavailable")

// Request is one decision's input.
type Request struct {
	Principal, Credential int64
	AuthMethod            string
	Org, Repo             int64
	RepoPath              string
	Op                    Op
	Ref                   string
	ActingFor             int64
	// Subject is the presented JWT's sub (issuer_token, federated); ActingForName the
	// acting-for user's login. PrincipalName is the principal's login: a Client looks it up
	// through Options.Names when it's empty.
	PrincipalName string
	Subject       string
	// ClientIP is the caller's address, as CheckRequest.client_ip.
	ClientIP      string
	ActingForName string
	// CountsExchanges, as a Server reads it, is CheckRequest.counts_exchanges: the router asks
	// CountExchange when told to. A Client always sends it.
	CountsExchanges bool
}

// Decision is the provider's answer.
type Decision struct {
	Allow  bool
	Reason string
	// Count asks for CountExchange before each exchange the answer admits (an allow with no
	// ref): the forge counts clones, fetches and pushes as they're made.
	Count bool
}

// Exchange is one git exchange for CountExchange, as git_access will record it.
type Exchange struct {
	Kind, Service, Transport string
	Wants, Haves             int32
	Shallow, Filter          bool
	GitProtocol, UserAgent   string
}

type key struct {
	principal, credential, actingFor, org, repo int64
	op                                          Op
	ref, subject, clientIP                      string
}

type entry struct {
	d   Decision
	exp time.Time
}

// Options configure a Client.
type Options struct {
	// Timeout bounds one Check call; 0 means 2s.
	Timeout time.Duration
	// MaxTTL caps a cached answer's life; 0 means 5m.
	MaxTTL time.Duration
	Clock  clockwork.Clock
	Log    *slog.Logger
	// Names looks up a principal's login for CheckRequest.principal_name, only when the
	// provider is asked; nil sends none. Answers are cached for MaxTTL.
	Names func(ctx context.Context, principal int64) (string, error)
}

// Client checks with a provider, through a cache.
type Client struct {
	conn *grpc.ClientConn
	c    authzv1.AuthzProviderServiceClient
	o    Options

	mu    sync.Mutex
	cache map[key]entry
	names map[int64]nameEntry
	// epoch counts invalidations: an answer asked for before one isn't cached after it.
	epoch uint64

	// Counters for metrics: answers from the cache, from the provider, and failures; and
	// exchanges counted (CountExchange calls).
	Hits, Calls, Errors, Counts atomic.Int64
}

// Dial connects to target; tls nil dials in plaintext (unix sockets).
func Dial(target string, tls credentials.TransportCredentials, o Options) (*Client, error) {
	if tls == nil {
		tls = insecure.NewCredentials()
	}
	conn, err := grpc.NewClient(target, grpc.WithTransportCredentials(tls))
	if err != nil {
		return nil, fmt.Errorf("authzprovider: %w", err)
	}
	return New(conn, o), nil
}

// New wraps a connection.
func New(conn *grpc.ClientConn, o Options) *Client {
	if o.Timeout <= 0 {
		o.Timeout = 2 * time.Second
	}
	if o.MaxTTL <= 0 {
		o.MaxTTL = 5 * time.Minute
	}
	if o.Clock == nil {
		o.Clock = clockwork.NewRealClock()
	}
	if o.Log == nil {
		o.Log = slog.Default()
	}
	return &Client{conn: conn, c: authzv1.NewAuthzProviderServiceClient(conn), o: o, cache: map[key]entry{}, names: map[int64]nameEntry{}}
}

// Close closes the connection.
func (c *Client) Close() error { return c.conn.Close() }

func keyOf(r Request) key {
	return key{principal: r.Principal, credential: r.Credential, actingFor: r.ActingFor, org: r.Org, repo: r.Repo, op: r.Op, ref: r.Ref,
		subject: r.Subject, clientIP: r.ClientIP}
}

// Check decides r, from the cache when an answer there is still valid.
func (c *Client) Check(ctx context.Context, r Request) (Decision, error) {
	k := keyOf(r)
	now := c.o.Clock.Now()
	c.mu.Lock()
	e, ok := c.cache[k]
	c.mu.Unlock()
	if ok && now.Before(e.exp) {
		c.Hits.Add(1)
		return e.d, nil
	}
	return c.ask(ctx, r, k)
}

// Fresh decides r with the provider, ignoring the cache: the commit-time re-check (design
// §11.4), so a revocation never waits out a TTL for a write. An unreachable provider is
// ErrUnavailable even with a cached answer.
func (c *Client) Fresh(ctx context.Context, r Request) (Decision, error) {
	return c.ask(ctx, r, keyOf(r))
}

func (c *Client) ask(ctx context.Context, r Request, k key) (Decision, error) {
	c.Calls.Add(1)
	c.mu.Lock()
	epoch := c.epoch
	c.mu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, c.o.Timeout)
	defer cancel()
	resp, err := c.c.Check(ctx, c.request(ctx, r))
	if err != nil {
		c.Errors.Add(1)
		c.o.Log.WarnContext(ctx, "authz provider unreachable", "op", r.Op.String(), "repo", r.Repo, "err", err)
		return Decision{}, fmt.Errorf("%w: %w", ErrUnavailable, err)
	}
	d := Decision{Allow: resp.GetAllow(), Reason: resp.GetReason(), Count: resp.GetAllow() && resp.GetCountExchanges() && r.Ref == ""}
	if ttl := min(resp.GetTtl().AsDuration(), c.o.MaxTTL); ttl > 0 {
		now := c.o.Clock.Now()
		c.mu.Lock()
		defer c.mu.Unlock()
		if c.epoch != epoch {
			return d, nil // invalidated while asking: answer this call, cache nothing
		}
		if len(c.cache) >= 100000 {
			for k, e := range c.cache {
				if now.After(e.exp) {
					delete(c.cache, k)
				}
			}
		}
		c.cache[k] = entry{d: d, exp: now.Add(ttl)}
	}
	return d, nil
}

func (c *Client) request(ctx context.Context, r Request) *authzv1.CheckRequest {
	return &authzv1.CheckRequest{PrincipalId: r.Principal,
		CredentialId: r.Credential, AuthMethod: r.AuthMethod, OrgId: r.Org, RepositoryId: r.Repo, RepositoryPath: r.RepoPath,
		Op: r.Op, Ref: r.Ref, ActingForPrincipalId: r.ActingFor, PrincipalName: c.nameOf(ctx, r),
		Subject: r.Subject, ActingForPrincipalName: r.ActingForName, ClientIp: r.ClientIP, CountsExchanges: true}
}

// CountExchange asks the provider to count x, an exchange r's answer (marked Count) admits,
// and whether it may go ahead. It is never cached. Any failure, a provider without the method
// included, is ErrUnavailable: an exchange the forge must count is never served uncounted.
func (c *Client) CountExchange(ctx context.Context, r Request, x Exchange) (Decision, error) {
	c.Counts.Add(1)
	ctx, cancel := context.WithTimeout(ctx, c.o.Timeout)
	defer cancel()
	resp, err := c.c.CountExchange(ctx, &authzv1.CountExchangeRequest{Check: c.request(ctx, r), Kind: x.Kind, Service: x.Service,
		Transport: x.Transport, Wants: x.Wants, Haves: x.Haves, Shallow: x.Shallow, Filter: x.Filter, GitProtocol: x.GitProtocol,
		UserAgent: x.UserAgent})
	if err != nil {
		c.Errors.Add(1)
		c.o.Log.WarnContext(ctx, "authz provider: count an exchange", "kind", x.Kind, "repo", r.Repo, "err", err)
		return Decision{}, fmt.Errorf("%w: %w", ErrUnavailable, err)
	}
	return Decision{Allow: resp.GetAllow(), Reason: resp.GetReason()}, nil
}

// LFSAuth is where a client finds a repo's Git LFS files, and what it sends there.
type LFSAuth struct {
	Href      string
	Header    map[string]string
	ExpiresIn time.Duration
}

// ErrNoLFS means the provider serves no Git LFS; ErrDenied, that it refused the caller.
var (
	ErrNoLFS  = errors.New("authzprovider: no Git LFS")
	ErrDenied = errors.New("authzprovider: denied")
)

// LFSAuthenticate asks the provider for r's Git LFS access. It is never cached.
func (c *Client) LFSAuthenticate(ctx context.Context, r Request) (LFSAuth, error) {
	ctx, cancel := context.WithTimeout(ctx, c.o.Timeout)
	defer cancel()
	resp, err := c.c.LFSAuthenticate(ctx, &authzv1.LFSAuthenticateRequest{Check: c.request(ctx, r)})
	switch status.Code(err) {
	case codes.OK:
	case codes.Unimplemented:
		return LFSAuth{}, ErrNoLFS
	case codes.PermissionDenied, codes.NotFound:
		return LFSAuth{}, ErrDenied
	default:
		c.Errors.Add(1)
		c.o.Log.WarnContext(ctx, "authz provider: lfs authenticate", "repo", r.Repo, "err", err)
		return LFSAuth{}, fmt.Errorf("%w: %w", ErrUnavailable, err)
	}
	if resp.GetHref() == "" {
		return LFSAuth{}, ErrNoLFS
	}
	return LFSAuth{Href: resp.GetHref(), Header: resp.GetHeader(), ExpiresIn: resp.GetExpiresIn().AsDuration()}, nil
}

type nameEntry struct {
	name string
	exp  time.Time
}

func (c *Client) nameOf(ctx context.Context, r Request) string {
	if r.PrincipalName != "" {
		return r.PrincipalName
	}
	return c.name(ctx, r.Principal)
}

// name is principal's login through Options.Names, cached for MaxTTL. A failed lookup sends
// no name, and is logged: the provider decides by id, the name only helps it map.
func (c *Client) name(ctx context.Context, principal int64) string {
	if principal == 0 || c.o.Names == nil {
		return ""
	}
	now := c.o.Clock.Now()
	c.mu.Lock()
	e, ok := c.names[principal]
	c.mu.Unlock()
	if ok && now.Before(e.exp) {
		return e.name
	}
	n, err := c.o.Names(ctx, principal)
	if err != nil {
		c.o.Log.WarnContext(ctx, "authz provider: principal name lookup", "principal", principal, "err", err)
		return ""
	}
	c.mu.Lock()
	if len(c.names) >= 100000 {
		clear(c.names)
	}
	c.names[principal] = nameEntry{name: n, exp: now.Add(c.o.MaxTTL)}
	c.mu.Unlock()
	return n
}

// ForgetName drops principal's cached login, or every one for 0: gitdb's own principals
// NOTIFY, since an erasure renames a principal.
func (c *Client) ForgetName(principal int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if principal == 0 {
		clear(c.names)
		return
	}
	delete(c.names, principal)
}

// Invalidate drops cached answers as inv says.
func (c *Client) Invalidate(inv *authzv1.Invalidation) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.epoch++
	if inv.GetAll() {
		clear(c.cache)
		clear(c.names)
		return
	}
	for _, p := range inv.GetPrincipalIds() {
		delete(c.names, p)
	}
	in := func(xs []int64, x int64) bool {
		for _, v := range xs {
			if v == x {
				return true
			}
		}
		return false
	}
	for k := range c.cache {
		if in(inv.GetPrincipalIds(), k.principal) || in(inv.GetPrincipalIds(), k.actingFor) ||
			in(inv.GetRepositoryIds(), k.repo) || in(inv.GetOrgIds(), k.org) {
			delete(c.cache, k)
		}
	}
}

// Watch follows the provider's invalidations until ctx ends, reconnecting with backoff.
// Each (re)connect drops the whole cache.
func (c *Client) Watch(ctx context.Context) {
	backoff := 100 * time.Millisecond
	for ctx.Err() == nil {
		st, err := c.c.Watch(ctx, &authzv1.WatchRequest{})
		if err == nil {
			c.Invalidate(&authzv1.Invalidation{All: true})
			for {
				m, err := st.Recv()
				if err != nil {
					break
				}
				backoff = 100 * time.Millisecond
				c.Invalidate(m.GetInvalidation())
			}
		}
		if ctx.Err() != nil {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
		backoff = min(2*backoff, 10*time.Second)
	}
}
