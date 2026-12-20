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
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"

	authzv1 "github.com/hyperspike/gitdb/internal/gen/gitdb/authz/v1"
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
}

// Decision is the provider's answer.
type Decision struct {
	Allow  bool
	Reason string
}

type key struct {
	principal, credential, actingFor, org, repo int64
	op                                          Op
	ref                                         string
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
}

// Client checks with a provider, through a cache.
type Client struct {
	conn *grpc.ClientConn
	c    authzv1.AuthzProviderServiceClient
	o    Options

	mu    sync.Mutex
	cache map[key]entry
	// epoch counts invalidations: an answer asked for before one isn't cached after it.
	epoch uint64

	// Counters for metrics: answers from the cache, from the provider, and failures.
	Hits, Calls, Errors atomic.Int64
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
	return &Client{conn: conn, c: authzv1.NewAuthzProviderServiceClient(conn), o: o, cache: map[key]entry{}}
}

// Close closes the connection.
func (c *Client) Close() error { return c.conn.Close() }

func keyOf(r Request) key {
	return key{principal: r.Principal, credential: r.Credential, actingFor: r.ActingFor, org: r.Org, repo: r.Repo, op: r.Op, ref: r.Ref}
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
	resp, err := c.c.Check(ctx, &authzv1.CheckRequest{PrincipalId: r.Principal,
		CredentialId: r.Credential, AuthMethod: r.AuthMethod, OrgId: r.Org, RepositoryId: r.Repo, RepositoryPath: r.RepoPath,
		Op: r.Op, Ref: r.Ref, ActingForPrincipalId: r.ActingFor})
	if err != nil {
		c.Errors.Add(1)
		c.o.Log.WarnContext(ctx, "authz provider unreachable", "op", r.Op.String(), "repo", r.Repo, "err", err)
		return Decision{}, fmt.Errorf("%w: %w", ErrUnavailable, err)
	}
	d := Decision{Allow: resp.GetAllow(), Reason: resp.GetReason()}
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

// Invalidate drops cached answers as inv says.
func (c *Client) Invalidate(inv *authzv1.Invalidation) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.epoch++
	if inv.GetAll() {
		clear(c.cache)
		return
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
