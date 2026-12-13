package store

import (
	"context"
	"errors"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

var tracer = otel.Tracer("github.com/hyperspike/gitdb/internal/store")

// queryTracer puts a span around each query that runs inside a sampled trace, such as a
// push's commit (M4.O3). A query with no recording parent gets none, so the reconciler's
// loops and heartbeats don't each start a trace of their own.
//
// The span is named by the sqlc query name, or by the statement's first keyword. It never
// carries the SQL text, the arguments or the server's message, which can hold repo paths or
// ref names (design §11.6): only the operation and, on failure, the SQLSTATE.
type queryTracer struct{}

func (queryTracer) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if !trace.SpanFromContext(ctx).IsRecording() {
		return ctx
	}
	op := QueryName(data.SQL)
	ctx, _ = tracer.Start(ctx, "pg "+op, trace.WithSpanKind(trace.SpanKindClient),
		trace.WithAttributes(attribute.String("db.system.name", "postgresql"), attribute.String("db.operation.name", op)))
	return ctx
}

func (queryTracer) TraceQueryEnd(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryEndData) {
	span := trace.SpanFromContext(ctx)
	if !span.IsRecording() {
		return
	}
	if data.Err != nil {
		desc := "error"
		var pgErr *pgconn.PgError
		if errors.As(data.Err, &pgErr) {
			desc = pgErr.Code
			span.SetAttributes(attribute.String("db.response.status_code", pgErr.Code))
		}
		span.SetStatus(codes.Error, desc)
	}
	span.End()
}

// QueryName returns the sqlc name of a query ("-- name: Foo :one"), or else its first keyword
// in upper case.
func QueryName(sql string) string {
	s := strings.TrimSpace(sql)
	if rest, ok := strings.CutPrefix(s, "-- name: "); ok {
		if name, _, ok := strings.Cut(rest, " "); ok && name != "" {
			return name
		}
	}
	for strings.HasPrefix(s, "--") {
		_, s, _ = strings.Cut(s, "\n")
		s = strings.TrimSpace(s)
	}
	word, _, _ := strings.Cut(s, " ")
	word, _, _ = strings.Cut(word, "\n")
	if word == "" {
		return "query"
	}
	return strings.ToUpper(strings.TrimRight(word, ";("))
}
