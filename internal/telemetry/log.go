package telemetry

import (
	"context"
	"io"
	"log/slog"
	"net"
	"strings"
)

// LogOptions configures NewLogger.
type LogOptions struct {
	Service  string // gitdb-router, gitdb-node, ...
	Instance string
	Level    string // debug, info, warn, error
	Format   string // json (default) or text
	Out      io.Writer
}

// forbiddenKeys carry repo paths or ref names, which are Restricted data and must never reach a
// log pipeline (design §11.6). gitdblint rejects them at build time; the handler redacts them at
// run time in case one arrives through a dynamic key.
var forbiddenKeys = map[string]bool{"path": true, "ref": true, "refname": true, "ref_name": true, "repo_path": true}

// Redacted replaces the value of a forbidden attribute.
const Redacted = "<redacted: design §11.6>"

// NewLogger returns a JSON (or text) logger that stamps every record with the service and
// instance, adds the txid and repo_id carried by the context, and redacts path and ref
// attributes.
func NewLogger(o LogOptions) *slog.Logger {
	var lvl slog.Level
	if err := lvl.UnmarshalText([]byte(o.Level)); err != nil {
		lvl = slog.LevelInfo
	}
	ho := &slog.HandlerOptions{Level: lvl, ReplaceAttr: redact}
	var h slog.Handler
	if o.Format == "text" {
		h = slog.NewTextHandler(o.Out, ho)
	} else {
		h = slog.NewJSONHandler(o.Out, ho)
	}
	return slog.New(&ctxHandler{h}).With(slog.String("service", o.Service), slog.String("instance", o.Instance))
}

// NewAccessLogger returns the JSON logger for read access records (M4.O3). Each record carries
// log=access, so a pipeline that merges streams can still route them: access logs are
// Confidential (design §11.6), kept access_log_retention, where the service log is Internal.
// Repos are named by id here too, and path and ref attributes are redacted as in NewLogger.
func NewAccessLogger(service, instance string, out io.Writer) *slog.Logger {
	return NewLogger(LogOptions{Service: service, Instance: instance, Level: "info", Out: out}).
		With(slog.String("log", "access"))
}

func redact(_ []string, a slog.Attr) slog.Attr {
	if forbiddenKeys[strings.ToLower(a.Key)] {
		return slog.String(a.Key, Redacted)
	}
	return a
}

type ctxKey struct{}

// WithTxID returns a context whose log records carry txid.
func WithTxID(ctx context.Context, txid string) context.Context {
	return withAttr(ctx, slog.String("txid", txid))
}

// WithRepoID returns a context whose log records carry repo_id. Logs name repos by id only,
// never by path (design §11.6).
func WithRepoID(ctx context.Context, repoID int64) context.Context {
	return withAttr(ctx, slog.Int64("repo_id", repoID))
}

func withAttr(ctx context.Context, a slog.Attr) context.Context {
	prev, _ := ctx.Value(ctxKey{}).([]slog.Attr)
	attrs := make([]slog.Attr, 0, len(prev)+1)
	for _, p := range prev {
		if p.Key != a.Key {
			attrs = append(attrs, p)
		}
	}
	return context.WithValue(ctx, ctxKey{}, append(attrs, a))
}

// ctxHandler adds the attributes carried by the record's context.
type ctxHandler struct{ slog.Handler }

func (h *ctxHandler) Handle(ctx context.Context, r slog.Record) error {
	if attrs, ok := ctx.Value(ctxKey{}).([]slog.Attr); ok {
		r.AddAttrs(attrs...)
	}
	return h.Handler.Handle(ctx, r)
}

func (h *ctxHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return &ctxHandler{h.Handler.WithAttrs(attrs)}
}

func (h *ctxHandler) WithGroup(name string) slog.Handler {
	return &ctxHandler{h.Handler.WithGroup(name)}
}

type clientAddrKey struct{}

// WithClientAddr returns a context carrying the client's address as the front door saw it.
// Only the access log records it (Confidential, design §11.6); it isn't added to every log
// record as WithRepoID is.
func WithClientAddr(ctx context.Context, addr string) context.Context {
	return context.WithValue(ctx, clientAddrKey{}, addr)
}

// ClientAddr is the address WithClientAddr stored, without its port; "" if none.
func ClientAddr(ctx context.Context) string {
	a, _ := ctx.Value(clientAddrKey{}).(string)
	if host, _, err := net.SplitHostPort(a); err == nil {
		return host
	}
	return a
}

type userAgentKey struct{}

// WithUserAgent returns a context carrying the client's software as the front door saw it: the
// HTTP User-Agent, or the SSH client's version string. Like the client's address, only the
// access records keep it (M5.E2).
func WithUserAgent(ctx context.Context, ua string) context.Context {
	return context.WithValue(ctx, userAgentKey{}, ua)
}

// UserAgent is what WithUserAgent stored; "" if none.
func UserAgent(ctx context.Context) string {
	ua, _ := ctx.Value(userAgentKey{}).(string)
	return ua
}
