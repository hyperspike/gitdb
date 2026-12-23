package router

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"

	"github.com/hyperspike/gitdb/api/client"
	gitv1 "github.com/hyperspike/gitdb/api/gen/gitdb/git/v1"
	"github.com/hyperspike/gitdb/internal/auth"
	"github.com/hyperspike/gitdb/internal/gitapi"
	"github.com/hyperspike/gitdb/internal/telemetry"
	"github.com/hyperspike/gitdb/internal/transport"
)

// The public git API (M5.R1). The router terminates it: it authenticates the caller with the
// same credentials as git over HTTPS (a token, an OIDC session or a federated JWT, as Bearer
// or Basic in the authorization metadata), resolves and authorizes the repo, and then either
// answers from PostgreSQL (RefService, RepositoryService.Exists and ObjectFormat) or forwards
// the request to a replica's read listener. Forwarding copies the frames as they are, except
// the first request's header, which is rewritten to name the repo by id and to ask for the
// generation the router chose (M5.R4). So the router needs to know nothing of a read RPC
// beyond its header, and a new one needs no router change.

const apiPrefix = "/gitdb.git.v1."

// forwarded lists the read RPCs a node serves; anything else under gitdb.git.v1 that the
// router doesn't serve itself is Unimplemented.
var forwarded = func() map[string]bool {
	m := map[string]bool{}
	add := func(d grpc.ServiceDesc, skip ...string) {
		for _, x := range d.Methods {
			m["/"+d.ServiceName+"/"+x.MethodName] = true
		}
		for _, x := range d.Streams {
			m["/"+d.ServiceName+"/"+x.StreamName] = true
		}
		for _, s := range skip {
			delete(m, "/"+d.ServiceName+"/"+s)
		}
	}
	add(gitv1.CommitService_ServiceDesc)
	add(gitv1.TreeService_ServiceDesc)
	add(gitv1.BlobService_ServiceDesc)
	add(gitv1.DiffService_ServiceDesc)
	add(gitv1.BlameService_ServiceDesc)
	add(gitv1.ArchiveService_ServiceDesc)
	add(gitv1.ConflictService_ServiceDesc)
	add(gitv1.ViewService_ServiceDesc)
	add(gitv1.RepositoryService_ServiceDesc, "Exists", "ObjectFormat", "SetHead")
	return m
}()

// localRepositoryDesc is RepositoryService with only the RPCs the router answers; the rest
// fall through to the forwarding handler.
var localRepositoryDesc = func() grpc.ServiceDesc {
	d := gitv1.RepositoryService_ServiceDesc
	d.Methods, d.Streams = nil, nil
	for _, m := range gitv1.RepositoryService_ServiceDesc.Methods {
		if m.MethodName == "Exists" || m.MethodName == "ObjectFormat" || m.MethodName == "SetHead" {
			d.Methods = append(d.Methods, m)
		}
	}
	return d
}()

// frame is a message forwarded without decoding.
type frame struct{ b []byte }

// apiCodec passes frames through and (un)marshals everything else as protobuf, so one server
// can both forward and answer.
type apiCodec struct{}

func (apiCodec) Marshal(v any) ([]byte, error) {
	if f, ok := v.(*frame); ok {
		return f.b, nil
	}
	m, ok := v.(proto.Message)
	if !ok {
		return nil, fmt.Errorf("router: can't marshal %T", v)
	}
	return proto.Marshal(m)
}

func (apiCodec) Unmarshal(data []byte, v any) error {
	if f, ok := v.(*frame); ok {
		f.b = append([]byte(nil), data...)
		return nil
	}
	m, ok := v.(proto.Message)
	if !ok {
		return fmt.Errorf("router: can't unmarshal into %T", v)
	}
	return proto.Unmarshal(data, m)
}

func (apiCodec) Name() string { return "proto" }

type apiMetrics struct {
	requests *prometheus.CounterVec
	seconds  *prometheus.HistogramVec
	retries  prometheus.Counter
	streams  prometheus.Gauge
}

func newAPIMetrics(reg prometheus.Registerer) apiMetrics {
	m := apiMetrics{
		requests: prometheus.NewCounterVec(prometheus.CounterOpts{Name: "gitdb_api_requests_total",
			Help: "Public git API calls by method and gRPC code (M5)."}, []string{"method", "code"}),
		seconds: prometheus.NewHistogramVec(prometheus.HistogramOpts{Name: "gitdb_api_seconds",
			Help:    "Public git API call duration at the router, replica choice included (M5).",
			Buckets: prometheus.ExponentialBuckets(0.001, 2, 18)}, []string{"method"}),
		retries: prometheus.NewCounter(prometheus.CounterOpts{Name: "gitdb_api_replica_retries_total",
			Help: "API reads moved to another replica before any answer was sent (M5.R1)."}),
		streams: prometheus.NewGauge(prometheus.GaugeOpts{Name: "gitdb_api_event_streams",
			Help: "Ref event streams open on this router (M5.E1)."}),
	}
	if reg != nil {
		reg.MustRegister(m.requests, m.seconds, m.retries, m.streams)
	}
	return m
}

// NewAPIServer returns a gRPC server for the public git API with opts (TLS, interceptors)
// added. The caller serves it on api_listen.
func (r *Router) NewAPIServer(opts ...grpc.ServerOption) *grpc.Server {
	r.apiOnce.Do(func() { r.api = newAPIMetrics(r.cfg.Registerer) })
	opts = append(append([]grpc.ServerOption(nil), opts...),
		grpc.ForceServerCodec(apiCodec{}),
		grpc.UnknownServiceHandler(r.forward),
		grpc.ChainUnaryInterceptor(r.apiUnary),
	)
	s := grpc.NewServer(opts...)
	gitv1.RegisterRefServiceServer(s, refServer{r: r})
	gitv1.RegisterEventServiceServer(s, eventServer{r: r})
	s.RegisterService(&localRepositoryDesc, repositoryServer{r: r})
	gitv1.RegisterOperationServiceServer(s, operationServer{r: r})
	gitv1.RegisterMirrorServiceServer(s, mirrorServer{r: r})
	return s
}

// apiUnary records the router-answered calls. Forwarded ones and writes (writeCall,
// SetHead, MirrorService) record themselves.
func (r *Router) apiUnary(ctx context.Context, req any, info *grpc.UnaryServerInfo, h grpc.UnaryHandler) (any, error) {
	if strings.HasPrefix(info.FullMethod, opPrefix) || strings.HasPrefix(info.FullMethod, mirrorPrefix) ||
		info.FullMethod == gitv1.RepositoryService_SetHead_FullMethodName {
		return h(ctx, req)
	}
	start := time.Now()
	resp, err := h(ctx, req)
	r.observeAPI(ctx, info.FullMethod, start, err, "")
	return resp, err
}

func (r *Router) observeAPI(ctx context.Context, method string, start time.Time, err error, node transport.NodeID) {
	short := strings.TrimPrefix(method, apiPrefix)
	code := status.Code(err)
	r.api.requests.WithLabelValues(short, code.String()).Inc()
	r.api.seconds.WithLabelValues(short).Observe(time.Since(start).Seconds())
	if r.cfg.AccessLog == nil {
		return
	}
	attrs := []slog.Attr{slog.String("transport", "api"), slog.String("op", short), slog.String("code", code.String()),
		slog.Float64("duration_ms", float64(time.Since(start).Microseconds())/1000)}
	if node != "" {
		attrs = append(attrs, slog.String("node", string(node)))
	}
	if c, ok := ctx.Value(accessKey{}).(caller); ok && c.p != nil {
		attrs = append(attrs, slog.Int64("principal_id", c.p.ID), slog.String("principal_kind", c.p.Kind),
			slog.Int64("credential_id", c.p.CredentialID), slog.String("auth_method", c.p.Method))
	} else {
		attrs = append(attrs, slog.Bool("anonymous", true))
	}
	if a := telemetry.ClientAddr(ctx); a != "" {
		attrs = append(attrs, slog.String("client_addr", a))
	}
	r.cfg.AccessLog.LogAttrs(ctx, slog.LevelInfo, "read", attrs...)
}

// mdCredentials extracts the presented secret from the authorization metadata, as
// auth.Credentials does from an HTTP request.
func mdCredentials(md metadata.MD) (string, bool) {
	v := md.Get("authorization")
	if len(v) != 1 {
		return "", false
	}
	h := v[0]
	switch {
	case len(h) > 7 && strings.EqualFold(h[:7], "bearer "):
		return strings.TrimSpace(h[7:]), true
	case len(h) > 6 && strings.EqualFold(h[:6], "basic "):
		raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(h[6:]))
		if err != nil {
			return "", false
		}
		_, pw, ok := strings.Cut(string(raw), ":")
		return pw, ok && pw != ""
	}
	return "", false
}

// apiOpen authenticates the caller and resolves and authorizes the request's repo for need.
// A repo the caller can't read is NOT_FOUND, or UNAUTHENTICATED for an anonymous caller, so
// names don't leak (M1.I2).
func (r *Router) apiOpen(ctx context.Context, h *gitv1.ReadHeader, need auth.Role) (context.Context, Repo, error) {
	ctx, p, err := r.apiAuthenticate(ctx)
	if err != nil {
		return ctx, Repo{}, err
	}
	if h == nil {
		return ctx, Repo{}, status.Error(codes.InvalidArgument, "header.repository is required")
	}
	ctx, repo, err := r.apiRepo(ctx, p, h.GetRepository(), need)
	if err != nil {
		return ctx, Repo{}, err
	}
	if h.GetMinGeneration() < 0 {
		return ctx, Repo{}, status.Error(codes.InvalidArgument, "min_generation is negative")
	}
	if transport.Generation(h.GetMinGeneration()) > repo.Generation {
		return ctx, Repo{}, status.Errorf(codes.OutOfRange, "min_generation %d is above the repo's generation %d", h.GetMinGeneration(), repo.Generation)
	}
	if repo.Tier != "hot" {
		return ctx, Repo{}, status.Error(codes.FailedPrecondition, "repository is archived")
	}
	return ctx, repo, nil
}

// apiAuthenticate authenticates the call's credentials, if it has any; p is nil for an
// anonymous call.
func (r *Router) apiAuthenticate(ctx context.Context) (context.Context, *auth.Principal, error) {
	addr := ""
	if pr, ok := peer.FromContext(ctx); ok && pr.Addr != nil {
		addr = pr.Addr.String()
	}
	ctx = telemetry.WithClientAddr(ctx, addr)
	var p *auth.Principal
	if md, ok := metadata.FromIncomingContext(ctx); ok {
		if secret, has := mdCredentials(md); has {
			var err error
			if p, err = r.cfg.Auth.AuthenticateFrom(ctx, secret, addr); err != nil {
				switch {
				case errors.Is(err, auth.ErrRateLimited):
					return ctx, nil, status.Error(codes.ResourceExhausted, err.Error())
				case errors.Is(err, auth.ErrIssuerUnavailable):
					return ctx, nil, status.Error(codes.Unavailable, "token issuer unreachable, retry later")
				case errors.Is(err, auth.ErrUnauthenticated):
					return ctx, nil, status.Error(codes.Unauthenticated, "bad credentials")
				}
				return ctx, nil, r.apiInternal(ctx, "authenticate", err)
			}
		}
	}
	p, err := r.actingFor(ctx, p)
	if err != nil {
		return ctx, nil, err
	}
	return withCaller(ctx, "api", p), p, nil
}

// AuthenticateAdmin authenticates a gRPC AdminService call as the public API does, with
// gitdb-acting-for refused: admin calls are the caller's own. A nil principal is an anonymous
// caller.
func (r *Router) AuthenticateAdmin(ctx context.Context) (context.Context, *auth.Principal, error) {
	if md, ok := metadata.FromIncomingContext(ctx); ok && len(md.Get(actingForHeader)) > 0 {
		return ctx, nil, status.Errorf(codes.InvalidArgument, "%s isn't taken by admin calls", actingForHeader)
	}
	return r.apiAuthenticate(ctx)
}

// actingForHeader names the user a service acts for on a public API call (M5.A3).
const actingForHeader = client.ActingForHeader

// actingFor applies the call's acting-for header, if any: p must hold act_as, and the user
// must be an active user. It returns a copy of p, since authenticated principals are shared
// through the credential cache.
func (r *Router) actingFor(ctx context.Context, p *auth.Principal) (*auth.Principal, error) {
	md, _ := metadata.FromIncomingContext(ctx)
	vals := md.Get(actingForHeader)
	switch {
	case len(vals) == 0:
		return p, nil
	case len(vals) > 1 || vals[0] == "":
		return nil, status.Errorf(codes.InvalidArgument, "%s takes one user name", actingForHeader)
	case p == nil:
		return nil, status.Error(codes.Unauthenticated, "acting for a user needs credentials")
	}
	id, err := r.cfg.Store.ActingFor(ctx, p, vals[0])
	switch {
	case errors.Is(err, ErrForbidden):
		return nil, status.Error(codes.PermissionDenied, "acting for a user needs act_as")
	case errors.Is(err, ErrNotFound):
		return nil, status.Errorf(codes.PermissionDenied, "no active user %q to act for", vals[0])
	case err != nil:
		return nil, r.apiInternal(ctx, "acting for", err)
	}
	cp := *p
	cp.ActingFor, cp.ActingForName = id, vals[0]
	return &cp, nil
}

// apiHidden is the answer for something p may not see: NOT_FOUND, so names don't leak, or
// UNAUTHENTICATED for an anonymous caller, who might see it after signing in.
func apiHidden(p *auth.Principal, what string) error {
	if p == nil {
		return status.Error(codes.Unauthenticated, "credentials required")
	}
	return status.Error(codes.NotFound, what+" not found")
}

// apiRepo resolves the repo by id or path and checks p has at least need on it.
func (r *Router) apiRepo(ctx context.Context, p *auth.Principal, which *gitv1.Repository, need auth.Role) (context.Context, Repo, error) {
	ctx, repo, _, err := r.apiRepoRole(ctx, p, which, need)
	return ctx, repo, err
}

// apiRepoRole is apiRepo, also returning p's role on the repo.
func (r *Router) apiRepoRole(ctx context.Context, p *auth.Principal, which *gitv1.Repository, need auth.Role) (context.Context, Repo, auth.Role, error) {
	var repo Repo
	var err error
	switch x := which.GetRepo().(type) {
	case *gitv1.Repository_Id:
		repo, err = r.cfg.Store.ResolveRepoByID(ctx, transport.RepoID(x.Id))
	case *gitv1.Repository_Path:
		repo, err = r.cfg.Store.ResolveRepo(ctx, x.Path)
	default:
		return ctx, Repo{}, 0, status.Error(codes.InvalidArgument, "repository is empty")
	}
	if errors.Is(err, ErrNotFound) {
		return ctx, Repo{}, 0, apiHidden(p, "repository")
	}
	if err != nil {
		return ctx, Repo{}, 0, r.apiInternal(ctx, "resolve repo", err)
	}
	ctx = telemetry.WithRepoID(ctx, int64(repo.ID))
	role, err := r.role(ctx, repo, p)
	if errors.Is(err, ErrAuthzUnavailable) {
		r.cfg.Log.WarnContext(ctx, "api: authorize", "err", err)
		return ctx, Repo{}, 0, status.Error(codes.Unavailable, "authorization is unavailable; retry")
	}
	if err != nil {
		return ctx, Repo{}, 0, r.apiInternal(ctx, "authorize", err)
	}
	switch {
	case role >= need:
		return ctx, repo, role, nil
	case role < auth.Read:
		return ctx, Repo{}, 0, apiHidden(p, "repository")
	default:
		return ctx, Repo{}, 0, status.Error(codes.PermissionDenied, "permission denied")
	}
}

func (r *Router) apiInternal(ctx context.Context, what string, err error) error {
	r.cfg.Log.ErrorContext(ctx, "api: "+what, "err", err)
	return status.Error(codes.Internal, "internal error")
}

// readHeader decodes a request's field 1, the ReadHeader, and nothing else.
func readHeader(b []byte) (*gitv1.ReadHeader, error) {
	h := &gitv1.ReadHeader{}
	for len(b) > 0 {
		num, typ, n := protowire.ConsumeTag(b)
		if n < 0 {
			return nil, protowire.ParseError(n)
		}
		b = b[n:]
		if num == 1 && typ == protowire.BytesType {
			v, m := protowire.ConsumeBytes(b)
			if m < 0 {
				return nil, protowire.ParseError(m)
			}
			// Repeated occurrences of a message field merge, as proto.Unmarshal would.
			if err := (proto.UnmarshalOptions{Merge: true}).Unmarshal(v, h); err != nil {
				return nil, err
			}
			b = b[m:]
			continue
		}
		m := protowire.ConsumeFieldValue(num, typ, b)
		if m < 0 {
			return nil, protowire.ParseError(m)
		}
		b = b[m:]
	}
	return h, nil
}

// rewriteHeader replaces a request's field 1 with h.
func rewriteHeader(b []byte, h *gitv1.ReadHeader) ([]byte, error) {
	out := make([]byte, 0, len(b)+32)
	for len(b) > 0 {
		num, typ, n := protowire.ConsumeTag(b)
		if n < 0 {
			return nil, protowire.ParseError(n)
		}
		m := protowire.ConsumeFieldValue(num, typ, b[n:])
		if m < 0 {
			return nil, protowire.ParseError(m)
		}
		if num != 1 {
			out = append(out, b[:n+m]...)
		}
		b = b[n+m:]
	}
	hb, err := proto.Marshal(h)
	if err != nil {
		return nil, err
	}
	out = protowire.AppendTag(out, 1, protowire.BytesType)
	return protowire.AppendBytes(out, hb), nil
}

// maxReplicaTries bounds how many replicas a read tries before any answer is sent.
const maxReplicaTries = 3

// forward is the handler for every forwarded read RPC (grpc.UnknownServiceHandler).
func (r *Router) forward(_ any, ss grpc.ServerStream) (err error) {
	start := time.Now()
	method, _ := grpc.MethodFromServerStream(ss)
	ctx := ss.Context()
	var node transport.NodeID
	defer func() { r.observeAPI(ctx, method, start, err, node) }()
	if !forwarded[method] {
		return status.Errorf(codes.Unimplemented, "unknown method %s", method)
	}
	var req frame
	if err := ss.RecvMsg(&req); err != nil {
		return err
	}
	h, err := readHeader(req.b)
	if err != nil {
		return status.Error(codes.InvalidArgument, "bad request: "+err.Error())
	}
	ctx, repo, err := r.apiOpen(ctx, h, auth.Read)
	if err != nil {
		return err
	}
	out := metadata.Pairs(gitapi.MDHead, repo.Head, gitapi.MDObjectFormat, repo.ObjectFormat)
	skip := map[transport.NodeID]bool{}
	for try := 0; ; try++ {
		if try > 0 {
			r.api.retries.Inc()
		}
		var gen transport.Generation
		node, gen, err = r.pickReplica(ctx, repo, skip)
		if err != nil {
			if errors.Is(err, errNoReplica) {
				return status.Error(codes.Unavailable, "no replica available, retry")
			}
			return status.FromContextError(err).Err()
		}
		if gen < transport.Generation(h.GetMinGeneration()) {
			return status.Errorf(codes.Unavailable, "no replica has reached generation %d yet, retry", h.GetMinGeneration())
		}
		fwd := &gitv1.ReadHeader{Repository: &gitv1.Repository{Repo: &gitv1.Repository_Id{Id: int64(repo.ID)}}, MinGeneration: int64(gen)}
		body, err := rewriteHeader(req.b, fwd)
		if err != nil {
			return status.Error(codes.InvalidArgument, "bad request: "+err.Error())
		}
		sent, err := r.forwardTo(metadata.NewOutgoingContext(ctx, out), node, method, body, ss)
		if err == nil || sent || try+1 >= maxReplicaTries || status.Code(err) != codes.Unavailable {
			return err
		}
		r.cfg.Log.WarnContext(ctx, "api read: replica unavailable, trying another", "node", node, "err", err)
		skip[node] = true
	}
}

// forwardTo runs one forwarded call on node and relays its answers. sent says whether any
// answer reached the caller, after which the call can't move to another replica.
func (r *Router) forwardTo(ctx context.Context, node transport.NodeID, method string, body []byte, ss grpc.ServerStream) (sent bool, err error) {
	cl, err := r.cfg.Nodes.Get(node)
	if err != nil {
		return false, status.Error(codes.Unavailable, err.Error())
	}
	conn, err := cl.Reads()
	if err != nil {
		return false, status.Error(codes.Unavailable, err.Error())
	}
	r.track(node, 1)
	defer r.track(node, -1)
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	cs, err := conn.NewStream(ctx, &grpc.StreamDesc{ServerStreams: true, ClientStreams: true}, method, grpc.ForceCodec(apiCodec{}))
	if err != nil {
		return false, err
	}
	if err := cs.SendMsg(&frame{b: body}); err != nil && !errors.Is(err, io.EOF) {
		return false, err
	}
	if err := cs.CloseSend(); err != nil {
		return false, err
	}
	for {
		var resp frame
		if err := cs.RecvMsg(&resp); err != nil {
			if errors.Is(err, io.EOF) {
				return sent, nil
			}
			return sent, err
		}
		if err := ss.SendMsg(&resp); err != nil {
			return true, err
		}
		sent = true
	}
}
