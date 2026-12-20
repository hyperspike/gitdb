package grpc

import (
	"context"
	"errors"
	"io"
	"net"
	"sync"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/status"

	"github.com/hyperspike/gitdb/internal/certs"
	nodev1 "github.com/hyperspike/gitdb/internal/gen/gitdb/node/v1"
	"github.com/hyperspike/gitdb/internal/transport"
)

// ServerOptions configures a node's two gRPC servers.
type ServerOptions struct {
	// TLS is the node's mTLS server credentials (ServerTLS); nil serves without TLS and
	// without checking callers (tests only).
	TLS credentials.TransportCredentials
	// TrustDomain of the callers' identities, which decide the RPCs they may call
	// (methodRoles); empty means certs.DefaultTrustDomain.
	TrustDomain string
	// Flow-control windows of the bulk server.
	BulkStreamWindow, BulkConnWindow int32
	// Extra options for both servers, e.g. telemetry interceptors.
	Options []grpc.ServerOption
}

// Server is a node's control and bulk gRPC servers, each on its own listener (design §10.1):
// splitting only the client connections isn't enough, because a shared server process is the
// next place a control RPC can queue behind bulk work.
type Server struct {
	Control *grpc.Server
	Bulk    *grpc.Server
}

// NewServer serves h.
func NewServer(h transport.NodeServer, o ServerOptions) *Server {
	base := append([]grpc.ServerOption(nil), o.Options...)
	if o.TLS != nil {
		td := o.TrustDomain
		if td == "" {
			td = certs.DefaultTrustDomain
		}
		// After o.Options, so the telemetry interceptors count refused calls too.
		base = append(append(base, grpc.Creds(o.TLS)), authzOptions(td)...)
	}
	ctrl := grpc.NewServer(base...)
	nodev1.RegisterControlServiceServer(ctrl, &controlServer{h: h})

	bulkOpts := append(base, grpc.ForceServerCodecV2(newBulkCodec()))
	if o.BulkStreamWindow > 0 {
		bulkOpts = append(bulkOpts, grpc.InitialWindowSize(o.BulkStreamWindow))
	}
	if o.BulkConnWindow > 0 {
		bulkOpts = append(bulkOpts, grpc.InitialConnWindowSize(o.BulkConnWindow))
	}
	bulk := grpc.NewServer(bulkOpts...)
	nodev1.RegisterBulkServiceServer(bulk, &bulkServer{h: h})
	return &Server{Control: ctrl, Bulk: bulk}
}

// NewReadServer is a node's third gRPC server, for the public git API's reads (M5.R1), on a
// listener of its own: blame or archive load queues there, not behind or in front of control
// RPCs and upload-pack. register adds the services (gitapi.Server.Register). Only the router
// may call it.
func NewReadServer(register func(grpc.ServiceRegistrar), o ServerOptions) *grpc.Server {
	opts := append([]grpc.ServerOption(nil), o.Options...)
	if o.TLS != nil {
		td := o.TrustDomain
		if td == "" {
			td = certs.DefaultTrustDomain
		}
		opts = append(append(opts, grpc.Creds(o.TLS)), authzOptions(td)...)
	}
	s := grpc.NewServer(opts...)
	register(s)
	return s
}

// Serve serves both listeners until one fails or both are stopped.
func (s *Server) Serve(control, bulk net.Listener) error {
	errc := make(chan error, 2)
	go func() { errc <- s.Control.Serve(control) }()
	go func() { errc <- s.Bulk.Serve(bulk) }()
	err := <-errc
	s.Stop()
	return errors.Join(err, <-errc)
}

// GracefulStop stops accepting RPCs and waits for running ones.
func (s *Server) GracefulStop() {
	s.Control.GracefulStop()
	s.Bulk.GracefulStop()
}

// Stop closes every connection now.
func (s *Server) Stop() {
	s.Control.Stop()
	s.Bulk.Stop()
}

// toStatus maps a handler error to a gRPC status, so that transport errors survive the hop.
func toStatus(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, transport.ErrUnavailable):
		return status.Error(codes.Unavailable, err.Error())
	case errors.Is(err, transport.ErrRepoNotFound):
		return status.Error(codes.NotFound, err.Error())
	case errors.Is(err, transport.ErrConflict):
		return status.Error(codes.FailedPrecondition, err.Error())
	case errors.Is(err, transport.ErrRejected):
		return status.Error(codes.InvalidArgument, err.Error())
	case errors.Is(err, context.DeadlineExceeded):
		return status.Error(codes.DeadlineExceeded, err.Error())
	case errors.Is(err, context.Canceled):
		return status.Error(codes.Canceled, err.Error())
	}
	if _, ok := status.FromError(err); ok {
		return err
	}
	return status.Error(codes.Unknown, err.Error())
}

func badTxID() error { return status.Error(codes.InvalidArgument, "txid must be 16 bytes") }

type controlServer struct {
	nodev1.UnimplementedControlServiceServer
	h transport.NodeServer
}

func (s *controlServer) Promote(ctx context.Context, r *nodev1.PromoteRequest) (*nodev1.PromoteResponse, error) {
	tx, ok := txidFromPB(r.GetTxid())
	if !ok {
		return nil, badTxID()
	}
	st, err := s.h.Promote(ctx, transport.RepoID(r.GetRepoId()), tx)
	if err != nil {
		return nil, toStatus(err)
	}
	return &nodev1.PromoteResponse{State: txnStateToPB(st)}, nil
}

func (s *controlServer) Abort(ctx context.Context, r *nodev1.AbortRequest) (*nodev1.AbortResponse, error) {
	tx, ok := txidFromPB(r.GetTxid())
	if !ok {
		return nil, badTxID()
	}
	st, err := s.h.Abort(ctx, transport.RepoID(r.GetRepoId()), tx)
	if err != nil {
		return nil, toStatus(err)
	}
	return &nodev1.AbortResponse{State: txnStateToPB(st)}, nil
}

func (s *controlServer) Apply(ctx context.Context, r *nodev1.ApplyRequest) (*nodev1.ApplyResponse, error) {
	g, err := s.h.Apply(ctx, transport.RepoID(r.GetRepoId()), transport.Generation(r.GetGeneration()))
	if err != nil {
		return nil, toStatus(err)
	}
	return &nodev1.ApplyResponse{AppliedGeneration: int64(g)}, nil
}

func (s *controlServer) Heal(ctx context.Context, r *nodev1.HealRequest) (*nodev1.HealResponse, error) {
	g, err := s.h.Heal(ctx, transport.RepoID(r.GetRepoId()), transport.Generation(r.GetTargetGeneration()), transport.NodeID(r.GetSiblingHint()))
	if err != nil {
		return nil, toStatus(err)
	}
	return &nodev1.HealResponse{AppliedGeneration: int64(g)}, nil
}

func (s *controlServer) RunHooks(ctx context.Context, r *nodev1.RunHooksRequest) (*nodev1.RunHooksResponse, error) {
	tx, ok := txidFromPB(r.GetTxid())
	if !ok {
		return nil, badTxID()
	}
	res, err := s.h.RunHooks(ctx, transport.HookRequest{
		Repo: transport.RepoID(r.GetRepoId()), Tx: tx, Commands: commandsFromPB(r.GetCommands()),
		BlockForce: r.GetBlockForce(), ProtectionLevel: protectionFromPB(r.GetProtectionLevel()), KnownTips: r.GetKnownTips(),
		PushOptions: r.GetPushOptions(), Pusher: r.GetPusher(), RepoPath: r.GetRepoPath(), Via: r.GetVia(), AuthMethod: r.GetAuthMethod(),
	})
	if err != nil {
		return nil, toStatus(err)
	}
	return hookResultToPB(res), nil
}

func (s *controlServer) CreateRepo(ctx context.Context, r *nodev1.CreateRepoRequest) (*nodev1.CreateRepoResponse, error) {
	g, err := s.h.CreateRepo(ctx, transport.RepoID(r.GetRepoId()), objectFormatFromPB(r.GetObjectFormat()), r.GetPoolId())
	if err != nil {
		return nil, toStatus(err)
	}
	return &nodev1.CreateRepoResponse{AppliedGeneration: int64(g)}, nil
}

func (s *controlServer) SyncPool(ctx context.Context, r *nodev1.SyncPoolRequest) (*nodev1.SyncPoolResponse, error) {
	members := make([]transport.RepoID, len(r.GetMembers()))
	for i, m := range r.GetMembers() {
		members[i] = transport.RepoID(m)
	}
	n, err := s.h.SyncPool(ctx, transport.PoolSync{Pool: r.GetPoolId(), ObjectFormat: objectFormatFromPB(r.GetObjectFormat()),
		Members: members, Repack: r.GetRepack(), Partial: r.GetPartial()})
	if err != nil {
		return nil, toStatus(err)
	}
	return &nodev1.SyncPoolResponse{Synced: int32(min(n, 1<<30))}, nil //nolint:gosec // clamped
}

func (s *controlServer) LeavePool(ctx context.Context, r *nodev1.LeavePoolRequest) (*nodev1.LeavePoolResponse, error) {
	if err := s.h.LeavePool(ctx, transport.RepoID(r.GetRepoId())); err != nil {
		return nil, toStatus(err)
	}
	return &nodev1.LeavePoolResponse{}, nil
}

func (s *controlServer) DeleteRepo(ctx context.Context, r *nodev1.DeleteRepoRequest) (*nodev1.DeleteRepoResponse, error) {
	if err := s.h.DeleteRepo(ctx, transport.RepoID(r.GetRepoId())); err != nil {
		return nil, toStatus(err)
	}
	return &nodev1.DeleteRepoResponse{}, nil
}

func (s *controlServer) DeletePool(ctx context.Context, r *nodev1.DeletePoolRequest) (*nodev1.DeletePoolResponse, error) {
	if err := s.h.DeletePool(ctx, r.GetPoolId()); err != nil {
		return nil, toStatus(err)
	}
	return &nodev1.DeletePoolResponse{}, nil
}

func (s *controlServer) Backup(ctx context.Context, r *nodev1.BackupRequest) (*nodev1.BackupResponse, error) {
	res, err := s.h.Backup(ctx, transport.BackupRequest{Repo: transport.RepoID(r.GetRepoId()), Org: r.GetOrgId(),
		ObjectFormat: objectFormatFromPB(r.GetObjectFormat()), Generation: transport.Generation(r.GetGeneration()),
		Kind: r.GetKind(), Base: transport.Generation(r.GetBaseGeneration()), Exclude: r.GetExclude(), DEK: r.GetDek(), Header: r.GetHeader()})
	if err != nil {
		return nil, toStatus(err)
	}
	return &nodev1.BackupResponse{Key: res.Key, Tips: res.Tips, Refs: int32(min(res.Refs, 1<<30)), //nolint:gosec // clamped
		Sha256: res.SHA256, Bytes: res.Bytes}, nil
}

func (s *controlServer) Restore(ctx context.Context, r *nodev1.RestoreRequest) (*nodev1.RestoreResponse, error) {
	tx, ok := txidFromPB(r.GetTxid())
	if !ok {
		return nil, badTxID()
	}
	req := transport.RestoreRequest{Repo: transport.RepoID(r.GetRepoId()), Tx: tx,
		ObjectFormat: objectFormatFromPB(r.GetObjectFormat()), Verify: r.GetVerify(), Rebuild: r.GetRebuild()}
	for _, b := range r.GetBundles() {
		req.Bundles = append(req.Bundles, transport.RestoreBundle{URL: b.GetUrl(), DEK: b.GetDek(), AAD: b.GetAad()})
	}
	res, err := s.h.Restore(ctx, req)
	if err != nil {
		return nil, toStatus(err)
	}
	out := &nodev1.RestoreResponse{}
	for _, ref := range res.Refs {
		out.Refs = append(out.Refs, &nodev1.BundleRef{Name: ref.Name, Target: ref.Target})
	}
	return out, nil
}

func (s *controlServer) ScanRepo(ctx context.Context, r *nodev1.ScanRepoRequest) (*nodev1.ScanRepoResponse, error) {
	res, err := s.h.ScanRepo(ctx, transport.ScanRequest{Repo: transport.RepoID(r.GetRepoId()), Generation: transport.Generation(r.GetGeneration()),
		Tips: r.GetTips(), Exclude: r.GetExclude(), Full: r.GetFull()})
	if err != nil {
		return nil, toStatus(err)
	}
	return &nodev1.ScanRepoResponse{Findings: findingsToPB(res.Findings), RulesVersion: res.RulesVersion, BlobsScanned: int64(res.Scanned)}, nil
}

func (s *controlServer) RunMaintenance(ctx context.Context, r *nodev1.RunMaintenanceRequest) (*nodev1.RunMaintenanceResponse, error) {
	g, err := s.h.RunMaintenance(ctx, transport.RepoID(r.GetRepoId()), maintenanceTaskFromPB(r.GetTask()), transport.Generation(r.GetGeneration()))
	if err != nil {
		return nil, toStatus(err)
	}
	return &nodev1.RunMaintenanceResponse{AppliedGeneration: int64(g)}, nil
}

type bulkServer struct {
	nodev1.UnimplementedBulkServiceServer
	h transport.NodeServer
}

// frameReader reads the data frames of a stream as an io.Reader. A handler can return while a
// goroutine it started is still reading (gitexec's stdin copier, once ctx is cancelled), so
// the frame's pooled buffer is only ever freed under mu, and a frame that arrives after close
// is freed by the reader. Read assumes one reader at a time, as io.Reader does; mu is not held
// across RecvMsg, so close never waits on the network.
type frameReader struct {
	s      grpc.ServerStream
	mu     sync.Mutex
	in     inFrame
	rest   []byte
	eof    bool
	closed bool
}

var errReaderClosed = errors.New("bulk stream: read after the handler returned")

func (r *frameReader) Read(b []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for len(r.rest) == 0 {
		if r.closed {
			return 0, errReaderClosed
		}
		if r.eof {
			return 0, io.EOF
		}
		r.in.free()
		next := inFrame{field: 2}
		r.mu.Unlock()
		err := r.s.RecvMsg(&next)
		r.mu.Lock()
		if r.closed {
			next.free()
			return 0, errReaderClosed
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				r.eof = true
				return 0, io.EOF
			}
			return 0, err
		}
		r.in = next
		if !r.in.isData {
			return 0, status.Error(codes.InvalidArgument, "bulk stream: header after data")
		}
		r.rest = r.in.data
	}
	n := copy(b, r.rest)
	r.rest = r.rest[n:]
	return n, nil
}

func (r *frameReader) close() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.closed, r.rest = true, nil
	r.in.free()
}

// frameWriter sends response data frames (field 1).
type frameWriter struct{ s grpc.ServerStream }

func (w frameWriter) Write(b []byte) (int, error) {
	return sendBytes(w.s, 1, b)
}

type readWriter struct {
	io.Reader
	io.Writer
}

func (s *bulkServer) Prepare(stream grpc.ClientStreamingServer[nodev1.PrepareRequest, nodev1.PrepareResponse]) error {
	first := &nodev1.PrepareRequest{}
	in := inFrame{field: 2, header: first}
	if err := stream.RecvMsg(&in); err != nil {
		return err
	}
	h := first.GetHeader()
	if in.isData || h == nil {
		in.free()
		return status.Error(codes.InvalidArgument, errHeaderExpected.Error())
	}
	tx, ok := txidFromPB(h.GetTxid())
	if !ok {
		return badTxID()
	}
	body := &frameReader{s: stream}
	defer body.close()
	p, err := s.h.Prepare(stream.Context(), transport.PrepareHeader{
		Repo: transport.RepoID(h.GetRepoId()), Tx: tx, Commands: commandsFromPB(h.GetCommands()),
		ObjectFormat: objectFormatFromPB(h.GetObjectFormat()), MaxInputSize: h.GetMaxInputSize(),
	}, body)
	if err != nil {
		return toStatus(err)
	}
	return stream.SendAndClose(&nodev1.PrepareResponse{InputSha256: p.SHA256, Size: p.Size})
}

func (s *bulkServer) UploadPack(stream grpc.BidiStreamingServer[nodev1.UploadPackRequest, nodev1.UploadPackResponse]) error {
	first := &nodev1.UploadPackRequest{}
	in := inFrame{field: 2, header: first}
	if err := stream.RecvMsg(&in); err != nil {
		return err
	}
	h := first.GetHeader()
	if in.isData || h == nil {
		in.free()
		return status.Error(codes.InvalidArgument, errHeaderExpected.Error())
	}
	body := &frameReader{s: stream}
	defer body.close()
	return toStatus(s.h.UploadPack(stream.Context(), transport.UploadPackHeader{
		Repo: transport.RepoID(h.GetRepoId()), GitProtocol: h.GetGitProtocol(), MinGeneration: transport.Generation(h.GetMinGeneration()), AdvertiseRefs: h.GetAdvertiseRefs(), Stateful: h.GetStateful(),
	}, readWriter{body, frameWriter{stream}}))
}

func (s *bulkServer) InternalFetch(stream grpc.BidiStreamingServer[nodev1.InternalFetchRequest, nodev1.InternalFetchResponse]) error {
	first := &nodev1.InternalFetchRequest{}
	in := inFrame{field: 2, header: first}
	if err := stream.RecvMsg(&in); err != nil {
		return err
	}
	h := first.GetHeader()
	if in.isData || h == nil {
		in.free()
		return status.Error(codes.InvalidArgument, errHeaderExpected.Error())
	}
	// A node fetches for itself only: the requester it names (whose replica the serving node
	// checks) must be the node its certificate says it is.
	if id, ok := peerIdentity(stream.Context()); ok && id.Name != h.GetRequester() {
		in.free()
		return status.Errorf(codes.PermissionDenied, "%s may not fetch as node %q", id, h.GetRequester())
	}
	body := &frameReader{s: stream}
	defer body.close()
	return toStatus(s.h.InternalFetch(stream.Context(), transport.InternalFetchHeader{
		Repo: transport.RepoID(h.GetRepoId()), GitProtocol: h.GetGitProtocol(), Requester: transport.NodeID(h.GetRequester()),
	}, readWriter{body, frameWriter{stream}}))
}
