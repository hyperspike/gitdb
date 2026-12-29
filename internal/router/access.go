package router

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"sync/atomic"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	"github.com/hyperspike/gitdb/internal/auth"
	"github.com/hyperspike/gitdb/internal/telemetry"
	"github.com/hyperspike/gitdb/internal/transport"
)

// Transports, as the access log names them.
const (
	viaHTTP = "http"
	viaSSH  = "ssh"
)

type accessKey struct{}

// caller is who a read is for, carried on the context from the front door to the access log.
type caller struct {
	transport string
	p         *auth.Principal // nil for an anonymous read of a public_read repo
}

func withCaller(ctx context.Context, transport string, p *auth.Principal) context.Context {
	return context.WithValue(ctx, accessKey{}, caller{transport: transport, p: p})
}

// readOp is one upload-pack exchange in flight: its span, its byte counts, and what the
// access log and read metrics need when it ends.
type readOp struct {
	ctx   context.Context
	span  trace.Span
	kind  string
	repo  Repo
	start time.Time
	at    time.Time       // start by the wall clock, for git_access
	in    *countingReader // nil when the exchange has no request body
	out   *countingWriter
	req   *sniffer // nil when the exchange has no request body
	proto string   // GIT_PROTOCOL
}

// beginRead starts an exchange of kind (advertise or fetch). The returned reader and writer
// count bytes, and the reader notes what the request asks for (M5.E2); they must be used in
// place of in and out. in may be nil.
func (r *Router) beginRead(ctx context.Context, kind string, repo Repo, gitProtocol string, in io.Reader, out io.Writer) (*readOp, io.Reader, io.Writer) {
	ctx, span := tracer.Start(ctx, "git.upload-pack", trace.WithAttributes(
		attribute.String("gitdb.read_kind", kind), attribute.Int64("gitdb.repo_id", int64(repo.ID)),
		attribute.Int64("gitdb.org_id", repo.Org)))
	op := &readOp{ctx: ctx, span: span, kind: kind, repo: repo, start: r.cfg.Clock.Now(), at: time.Now(), out: &countingWriter{w: out}, proto: gitProtocol}
	var rin io.Reader
	if in != nil {
		op.req = newSniffer(in)
		op.in = &countingReader{r: op.req}
		rin = op.in
	}
	return op, rin, op.out
}

// endRead records the exchange: read metrics, the span's outcome, and one access record
// (M4.O3) naming the principal, repo, replica, bytes and duration. node is "" when no replica
// was found.
func (r *Router) endRead(op *readOp, node transport.NodeID, gen transport.Generation, err error) {
	r.observeRead(op.kind, op.start, err)
	outcome := readOutcome(err)
	var in int64
	if op.in != nil {
		in = op.in.n.Load()
	}
	out := op.out.n.Load()
	op.span.SetAttributes(attribute.String("gitdb.node", string(node)), attribute.Int64("gitdb.generation", int64(gen)),
		attribute.Int64("gitdb.bytes_in", in), attribute.Int64("gitdb.bytes_out", out), attribute.String("gitdb.outcome", outcome))
	if err != nil {
		op.span.SetStatus(codes.Error, outcome)
	}
	op.span.End()
	c, _ := op.ctx.Value(accessKey{}).(caller)
	r.recordRead(op, c, node, in, out, outcome)
	if r.cfg.AccessLog == nil {
		return
	}
	attrs := []slog.Attr{
		slog.String("transport", c.transport),
		slog.String("op", op.kind),
		slog.Int64("org_id", op.repo.Org),
		// repo_id comes from the context, as in every log record.
		slog.String("node", string(node)),
		slog.Int64("generation", int64(gen)),
		slog.Int64("bytes_in", in),
		slog.Int64("bytes_out", out),
		slog.Float64("duration_ms", float64(r.cfg.Clock.Since(op.start).Microseconds())/1000),
		slog.String("outcome", outcome),
	}
	if c.p != nil {
		attrs = append(attrs, slog.Int64("principal_id", c.p.ID), slog.String("principal_kind", c.p.Kind),
			slog.Int64("credential_id", c.p.CredentialID), slog.String("auth_method", c.p.Method))
	} else {
		attrs = append(attrs, slog.Bool("anonymous", true))
	}
	// The client's address: the front door must keep it (design §10.3, requirement 3).
	if a := telemetry.ClientAddr(op.ctx); a != "" {
		attrs = append(attrs, slog.String("client_addr", a))
	}
	if id := telemetry.TraceID(op.ctx); id != "" {
		attrs = append(attrs, slog.String("trace_id", id))
	}
	r.cfg.AccessLog.LogAttrs(op.ctx, slog.LevelInfo, "read", attrs...)
}

// recordRead queues the exchange's git access record (M5.E2).
func (r *Router) recordRead(op *readOp, c caller, node transport.NodeID, in, out int64, outcome string) {
	if r.access == nil {
		return
	}
	q := op.req.result()
	a := r.newAccess(op.ctx, c.transport, svcUploadPack, c.p, op.at)
	a.Kind, a.Wants, a.Haves, a.Shallow, a.Filter = q.kind(), q.wants, q.haves, q.shallow, q.filter
	a.Org, a.Repo, a.RepoPath, a.GitProtocol, a.Node = op.repo.Org, op.repo.ID, op.repo.Path, op.proto, string(node)
	a.BytesIn, a.BytesOut, a.Duration, a.Outcome = in, out, r.cfg.Clock.Since(op.start), outcome
	// A v0 SSH session held for its count (exchange.go) and refused, or not counted.
	if g, _ := op.ctx.Value(gateKey{}).(*v0Gate); g != nil {
		var rejected *exchangeRefused
		switch err := g.result(); {
		case errors.As(err, &rejected):
			a.Outcome, a.Reason, a.Detail = outcomeRefused, reasonSecurity, rejected.msg
		case err != nil:
			a.Outcome = "unavailable"
		}
	}
	r.record(a)
}

// countingReader and countingWriter count bytes. The request copy runs on its own goroutine,
// and for an SSH session can outlive the exchange, so the counts are atomic.
type countingReader struct {
	r io.Reader
	n atomic.Int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n.Add(int64(n))
	return n, err
}

type countingWriter struct {
	w io.Writer
	n atomic.Int64
}

func (c *countingWriter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	c.n.Add(int64(n))
	return n, err
}
