package router

import (
	"context"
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
	in    *countingReader // nil when the exchange has no request body
	out   *countingWriter
}

// beginRead starts an exchange of kind (advertise or fetch). The returned reader and writer
// count bytes and must be used in place of in and out; in may be nil.
func (r *Router) beginRead(ctx context.Context, kind string, repo Repo, in io.Reader, out io.Writer) (*readOp, io.Reader, io.Writer) {
	ctx, span := tracer.Start(ctx, "git.upload-pack", trace.WithAttributes(
		attribute.String("gitdb.read_kind", kind), attribute.Int64("gitdb.repo_id", int64(repo.ID)),
		attribute.Int64("gitdb.org_id", repo.Org)))
	op := &readOp{ctx: ctx, span: span, kind: kind, repo: repo, start: r.cfg.Clock.Now(), out: &countingWriter{w: out}}
	var rin io.Reader
	if in != nil {
		op.in = &countingReader{r: in}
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
	if r.cfg.AccessLog == nil {
		return
	}
	c, _ := op.ctx.Value(accessKey{}).(caller)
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
