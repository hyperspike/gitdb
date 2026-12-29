package router

import (
	"bytes"
	"context"
	"errors"
	"io"
	"sync"
	"time"

	"github.com/hyperspike/gitdb/internal/auth"
	"github.com/hyperspike/gitdb/internal/authzprovider"
	"github.com/hyperspike/gitdb/internal/pktline"
	"github.com/hyperspike/gitdb/internal/telemetry"
)

// Counted exchanges (authz.proto, CountExchange). A provider whose rules count clones, fetches
// and pushes as they're made marks the role answers it gives such a caller (Decision.Count).
// Those answers are cached as any others, but before each exchange they admit, the router asks
// the provider to count it, never from a cache: what git_access will record one row for, with
// the kind it will record. So the forge's counts are the git_access stream's, made in time to
// refuse the exchange that crosses a limit. Without the mark, nothing is asked: an exchange
// costs what it did.
//
// Where the kind is known before anything is served:
//   - an advertisement (GET info/refs, or a v2 SSH session's first exchange);
//   - an HTTPS POST, whose request is read (up to sniffLimit) before it goes to the node;
//   - a v2 SSH command, which is read whole already;
//   - a v0 SSH session, held at its "done" (the node sends the pack only after it), or at the
//     flush that ends a request that wants nothing;
//   - a push, counted after its commit-time re-check, right before it commits, as git_access
//     records a push that commits.
//
// A refused exchange is recorded as a refusal (reason security_rule) rather than run; a
// provider that can't count fails it as retryable.

// reasonSecurity is a refusal by the provider's count of exchanges.
const reasonSecurity = "security_rule"

type countKey struct{}

// counting is what a counted caller's exchanges need: set on the context once the role
// answer asked for counts.
type counting struct {
	repo        Repo
	p           *auth.Principal
	transport   string
	gitProtocol string
}

// withCounting marks ctx's exchanges as counted when count is set.
func withCounting(ctx context.Context, count bool, repo Repo, p *auth.Principal, transport, gitProtocol string) context.Context {
	if !count {
		return ctx
	}
	return context.WithValue(ctx, countKey{}, &counting{repo: repo, p: p, transport: transport, gitProtocol: gitProtocol})
}

// counted says whether ctx's exchanges are counted.
func counted(ctx context.Context) bool {
	c, _ := ctx.Value(countKey{}).(*counting)
	return c != nil
}

// exchangeRefused is an exchange the provider refused: msg is what the client is told.
type exchangeRefused struct{ msg string }

func (e *exchangeRefused) Error() string { return e.msg }

// countExchange asks the provider to count an exchange of kind with what q asked for, when
// ctx's exchanges are counted. A refusal is recorded and returned as *exchangeRefused (record
// false leaves recording to the caller); a provider that can't count is ErrAuthzUnavailable.
func (r *Router) countExchange(ctx context.Context, service, kind string, q sniffed, record bool) error {
	c, _ := ctx.Value(countKey{}).(*counting)
	if c == nil || r.cfg.Provider == nil {
		return nil
	}
	op := authzprovider.Read
	if service == svcReceivePack {
		op = authzprovider.Write
	}
	x := authzprovider.Exchange{Kind: kind, Service: service, Transport: c.transport, Wants: q.wants, Haves: q.haves, Shallow: q.shallow,
		Filter: q.filter, GitProtocol: clean(c.gitProtocol, 256), UserAgent: clean(telemetry.UserAgent(ctx), 256)}
	d, err := r.cfg.Provider.CountExchange(ctx, providerRequest(ctx, c.repo, c.p, op, ""), x)
	if err != nil {
		return errors.Join(ErrAuthzUnavailable, err)
	}
	if d.Allow {
		return nil
	}
	msg := "gitdb: refused by the forge's security rules"
	if d.Reason != "" {
		msg = "gitdb: " + d.Reason
	}
	if record && r.access != nil {
		a := r.newAccess(ctx, c.transport, service, c.p, time.Now())
		a.Kind, a.Outcome, a.Reason, a.Detail = kind, outcomeRefused, reasonSecurity, msg
		a.Wants, a.Haves, a.Shallow, a.Filter = q.wants, q.haves, q.shallow, q.filter
		a.Org, a.Repo, a.RepoPath, a.GitProtocol = c.repo.Org, c.repo.ID, c.repo.Path, c.gitProtocol
		r.record(a)
	}
	return &exchangeRefused{msg: msg}
}

// sniffRequest is what a whole request asks for.
func sniffRequest(req []byte) sniffed {
	s := newSniffer(nil)
	s.feed(req)
	return s.result()
}

// readRequest reads an HTTPS upload-pack request for counting: up to sniffLimit of it, what the
// sniffer reads, and a reader that gives the whole request again.
func readRequest(body io.Reader) (sniffed, io.Reader, error) {
	buf, err := io.ReadAll(io.LimitReader(body, sniffLimit))
	if err != nil {
		return sniffed{}, nil, err
	}
	return sniffRequest(buf), io.MultiReader(bytes.NewReader(buf), body), nil
}

// v0Gate holds a protocol v0 SSH session's request, as it passes to the node, until the
// exchange is counted: before its "done", after which the node sends the pack, or before the
// flush that ends a request that wants nothing. One that ends before either is counted as it
// ends. Lines are passed one at a time, so the negotiation before "done" goes on as it would.
type v0Gate struct {
	src   io.Reader
	pr    *pktline.Reader
	s     *sniffer
	count func(sniffed) error
	buf   bytes.Buffer // a framed line not yet read

	mu     sync.Mutex
	passed bool // counted: the rest passes as it comes
	err    error
}

type gateKey struct{}

func newV0Gate(src io.Reader, count func(sniffed) error) *v0Gate {
	return &v0Gate{src: src, pr: pktline.NewReader(src), s: newSniffer(nil), count: count}
}

func (g *v0Gate) Read(p []byte) (int, error) {
	for g.buf.Len() == 0 {
		g.mu.Lock()
		passed, err := g.passed, g.err
		g.mu.Unlock()
		if err != nil {
			return 0, err
		}
		if passed {
			return g.src.Read(p)
		}
		k, line, err := g.pr.Read()
		if errors.Is(err, io.EOF) {
			if err := g.check(); err != nil {
				return 0, err
			}
			return 0, io.EOF
		}
		if err != nil {
			return 0, err
		}
		var framed bytes.Buffer
		w := pktline.NewWriter(&framed)
		switch k {
		case pktline.Flush:
			_ = w.Flush()
		case pktline.Delim:
			_ = w.Delim()
		case pktline.ResponseEnd:
			_ = w.ResponseEnd()
		default:
			_ = w.Data(line)
		}
		g.s.feed(framed.Bytes())
		end := (k == pktline.Data && bytes.Equal(bytes.TrimSuffix(line, []byte("\n")), []byte("done"))) ||
			(k == pktline.Flush && g.s.result().wants == 0)
		if end {
			if err := g.check(); err != nil {
				return 0, err
			}
		}
		g.buf.Write(framed.Bytes())
	}
	return g.buf.Read(p)
}

// check counts the exchange, once.
func (g *v0Gate) check() error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.passed {
		g.passed, g.err = true, g.count(g.s.result())
	}
	return g.err
}

// result is the count's error, once counted.
func (g *v0Gate) result() error {
	if g == nil {
		return nil
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.err
}
