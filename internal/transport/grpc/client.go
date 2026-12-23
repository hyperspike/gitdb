package grpc

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/backoff"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"

	nodev1 "github.com/hyperspike/gitdb/internal/gen/gitdb/node/v1"
	"github.com/hyperspike/gitdb/internal/transport"
)

// ClientOptions configures the connections to every node.
type ClientOptions struct {
	// TLS is the client's mTLS credentials; nil dials without TLS (tests and the in-process
	// cluster only).
	TLS credentials.TransportCredentials
	// ControlTimeout bounds every control RPC whose context has no earlier deadline
	// (control_rpc_timeout, design §13).
	ControlTimeout time.Duration
	// Flow-control windows of the bulk connections (bulk_stream_window, bulk_conn_window).
	BulkStreamWindow, BulkConnWindow int32
	// ReconnectMax caps the wait between redials of an unreachable node
	// (node_reconnect_backoff_max). gRPC's own default grows to 120s, which would keep a
	// restarted node unused for minutes. Zero means 1s.
	ReconnectMax time.Duration
	// Extra dial options for both connections, e.g. telemetry interceptors.
	DialOptions []grpc.DialOption
}

// Dialer returns a transport.Dialer that opens two ClientConns per node: control and bulk,
// to the node's two listeners (design §10.1–§10.2), so control RPCs never queue behind bulk
// bytes.
func Dialer(o ClientOptions) transport.Dialer {
	return func(a transport.NodeAddr) (transport.NodeClient, error) { return Dial(a, o) }
}

// Dial connects to one node.
func Dial(a transport.NodeAddr, o ClientOptions) (*Client, error) {
	creds := o.TLS
	if creds == nil {
		creds = insecure.NewCredentials()
	}
	base := append([]grpc.DialOption{grpc.WithTransportCredentials(creds)}, o.DialOptions...)
	if o.TLS != nil {
		// Verify the node's certificate against its node ID, not the address dialed: the
		// address may be a proxy (toxiproxy in e2e, a load balancer), and a node ID can't be
		// served by another node's certificate.
		base = append(base, grpc.WithAuthority(string(a.ID)))
	}
	maxDelay := o.ReconnectMax
	if maxDelay <= 0 {
		maxDelay = time.Second
	}
	base = append(base, grpc.WithConnectParams(grpc.ConnectParams{
		Backoff:           backoff.Config{BaseDelay: 100 * time.Millisecond, Multiplier: 1.6, Jitter: 0.2, MaxDelay: maxDelay},
		MinConnectTimeout: 5 * time.Second,
	}))
	// Control RPCs wait for a connection (within their deadline) rather than failing while a
	// redial is pending, so a node that just restarted is used as soon as it is back. Bulk
	// streams still fail fast: the tee decides what to do without a replica.
	ctrlOpts := append(append([]grpc.DialOption(nil), base...), grpc.WithDefaultCallOptions(grpc.WaitForReady(true)))
	ctrl, err := grpc.NewClient(a.ControlAddr, ctrlOpts...)
	if err != nil {
		return nil, fmt.Errorf("dial %s control: %w", a.ID, err)
	}
	bulkOpts := append(base,
		grpc.WithInitialWindowSize(o.BulkStreamWindow),
		grpc.WithInitialConnWindowSize(o.BulkConnWindow),
		grpc.WithDefaultCallOptions(grpc.ForceCodecV2(newBulkCodec())),
	)
	bulk, err := grpc.NewClient(a.BulkAddr, bulkOpts...)
	if err != nil {
		_ = ctrl.Close()
		return nil, fmt.Errorf("dial %s bulk: %w", a.ID, err)
	}
	c := &Client{
		id: a.ID, ctrlConn: ctrl, bulkConn: bulk, timeout: o.ControlTimeout,
		ctrl: nodev1.NewControlServiceClient(ctrl), bulk: nodev1.NewBulkServiceClient(bulk),
	}
	if a.ReadAddr != "" {
		// Reads fail fast, like bulk streams: the router moves them to another replica.
		if c.readConn, err = grpc.NewClient(a.ReadAddr, base...); err != nil {
			_, _ = ctrl.Close(), bulk.Close()
			return nil, fmt.Errorf("dial %s read: %w", a.ID, err)
		}
	}
	return c, nil
}

// Client is the gRPC transport.NodeClient.
type Client struct {
	id                 transport.NodeID
	ctrlConn, bulkConn *grpc.ClientConn
	readConn           *grpc.ClientConn // nil: the node has no read listener
	ctrl               nodev1.ControlServiceClient
	bulk               nodev1.BulkServiceClient
	timeout            time.Duration
}

var _ transport.NodeClient = (*Client)(nil)

// ID implements transport.NodeClient.
func (c *Client) ID() transport.NodeID { return c.id }

// Close implements transport.NodeClient.
func (c *Client) Close() error {
	err := errors.Join(c.ctrlConn.Close(), c.bulkConn.Close())
	if c.readConn != nil {
		err = errors.Join(err, c.readConn.Close())
	}
	return err
}

// Reads implements transport.NodeClient.
func (c *Client) Reads() (grpc.ClientConnInterface, error) {
	if c.readConn == nil {
		return nil, fmt.Errorf("%w: node %s has no read listener", transport.ErrUnavailable, c.id)
	}
	return c.readConn, nil
}

func (c *Client) ctx(ctx context.Context) (context.Context, context.CancelFunc) {
	if c.timeout <= 0 {
		return ctx, func() {}
	}
	if d, ok := ctx.Deadline(); ok && time.Until(d) <= c.timeout {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, c.timeout)
}

// wrap maps gRPC errors to transport errors: unreachable or timed-out nodes are
// transport.ErrUnavailable, so callers never inspect gRPC codes.
func (c *Client) wrap(op string, err error) error {
	if err == nil {
		return nil
	}
	switch status.Code(err) {
	case codes.Unavailable, codes.DeadlineExceeded:
		return fmt.Errorf("%s %s: %w: %w", c.id, op, transport.ErrUnavailable, err)
	case codes.Canceled:
		return fmt.Errorf("%s %s: %w: %w", c.id, op, context.Canceled, err)
	case codes.NotFound:
		return fmt.Errorf("%s %s: %w: %w", c.id, op, transport.ErrRepoNotFound, err)
	case codes.FailedPrecondition:
		return fmt.Errorf("%s %s: %w: %w", c.id, op, transport.ErrConflict, err)
	case codes.InvalidArgument:
		return fmt.Errorf("%s %s: %w: %w", c.id, op, transport.ErrRejected, err)
	}
	return fmt.Errorf("%s %s: %w", c.id, op, err)
}

// Promote implements transport.NodeClient.
func (c *Client) Promote(ctx context.Context, repo transport.RepoID, tx transport.TxID) error {
	ctx, cancel := c.ctx(ctx)
	defer cancel()
	r, err := c.ctrl.Promote(ctx, &nodev1.PromoteRequest{RepoId: int64(repo), Txid: tx[:]})
	if err != nil {
		return c.wrap("promote", err)
	}
	if r.State != nodev1.TxnState_TXN_STATE_PROMOTED {
		return fmt.Errorf("%s promote %s: node reports %s", c.id, tx, r.State)
	}
	return nil
}

// Abort implements transport.NodeClient. Aborting an unknown transaction succeeds.
func (c *Client) Abort(ctx context.Context, repo transport.RepoID, tx transport.TxID) error {
	ctx, cancel := c.ctx(ctx)
	defer cancel()
	_, err := c.ctrl.Abort(ctx, &nodev1.AbortRequest{RepoId: int64(repo), Txid: tx[:]})
	return c.wrap("abort", err)
}

// Apply implements transport.NodeClient.
func (c *Client) Apply(ctx context.Context, repo transport.RepoID, gen transport.Generation) (transport.Generation, error) {
	ctx, cancel := c.ctx(ctx)
	defer cancel()
	r, err := c.ctrl.Apply(ctx, &nodev1.ApplyRequest{RepoId: int64(repo), Generation: int64(gen)})
	if err != nil {
		return 0, c.wrap("apply", err)
	}
	return transport.Generation(r.AppliedGeneration), nil
}

// Heal implements transport.NodeClient.
func (c *Client) Heal(ctx context.Context, repo transport.RepoID, target transport.Generation, sibling transport.NodeID) (transport.Generation, error) {
	ctx, cancel := c.ctx(ctx)
	defer cancel()
	r, err := c.ctrl.Heal(ctx, &nodev1.HealRequest{RepoId: int64(repo), TargetGeneration: int64(target), SiblingHint: string(sibling)})
	if err != nil {
		return 0, c.wrap("heal", err)
	}
	return transport.Generation(r.AppliedGeneration), nil
}

// RunHooks implements transport.NodeClient. Hooks (a secret scan, the forge's policy hook)
// can take far longer than a control RPC, so the caller's deadline (hook_timeout) bounds it;
// the control timeout applies only when the caller has none.
func (c *Client) RunHooks(ctx context.Context, req transport.HookRequest) (transport.HookResult, error) {
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = c.ctx(ctx)
		defer cancel()
	}
	r, err := c.ctrl.RunHooks(ctx, hookRequestToPB(req))
	if err != nil {
		return transport.HookResult{}, c.wrap("run hooks", err)
	}
	return hookResultFromPB(r), nil
}

// CreateRepo implements transport.NodeClient.
func (c *Client) CreateRepo(ctx context.Context, repo transport.RepoID, objectFormat string, pool int64) error {
	ctx, cancel := c.ctx(ctx)
	defer cancel()
	_, err := c.ctrl.CreateRepo(ctx, &nodev1.CreateRepoRequest{RepoId: int64(repo), ObjectFormat: objectFormatToPB(objectFormat), PoolId: pool})
	return c.wrap("create repo", err)
}

// RunMaintenance implements transport.NodeClient. Maintenance can take far longer than a
// control RPC, so only the caller's deadline applies.
func (c *Client) RunMaintenance(ctx context.Context, repo transport.RepoID, task transport.MaintenanceTask, gen transport.Generation) error {
	_, err := c.ctrl.RunMaintenance(ctx, &nodev1.RunMaintenanceRequest{
		RepoId: int64(repo), Task: maintenanceTaskToPB(task), Generation: int64(gen)})
	return c.wrap("run maintenance", err)
}

// maxScanResult bounds a rescan's findings, some 300 bytes each: gRPC's default of 4 MiB is
// about 14,000, which an old repo's history can pass, and its scan would then never finish.
const maxScanResult = 64 << 20

// ScanRepo implements transport.NodeClient. Like maintenance it has no default deadline: a
// baseline of a large repo takes as long as it takes.
func (c *Client) ScanRepo(ctx context.Context, req transport.ScanRequest) (transport.ScanResult, error) {
	r, err := c.ctrl.ScanRepo(ctx, &nodev1.ScanRepoRequest{RepoId: int64(req.Repo), Generation: int64(req.Generation),
		Tips: req.Tips, Exclude: req.Exclude, Full: req.Full}, grpc.MaxCallRecvMsgSize(maxScanResult))
	if err != nil {
		return transport.ScanResult{}, c.wrap("scan repo", err)
	}
	return transport.ScanResult{Findings: findingsFromPB(r.GetFindings()), RulesVersion: r.GetRulesVersion(), Scanned: int(r.GetBlobsScanned())}, nil
}

// SyncPool implements transport.NodeClient. It has no default deadline: a pool's first sync
// copies a whole repo.
func (c *Client) SyncPool(ctx context.Context, req transport.PoolSync) (int, error) {
	members := make([]int64, len(req.Members))
	for i, m := range req.Members {
		members[i] = int64(m)
	}
	r, err := c.ctrl.SyncPool(ctx, &nodev1.SyncPoolRequest{PoolId: req.Pool, ObjectFormat: objectFormatToPB(req.ObjectFormat),
		Members: members, Repack: req.Repack, Partial: req.Partial})
	if err != nil {
		return 0, c.wrap("sync pool", err)
	}
	return int(r.GetSynced()), nil
}

// LeavePool implements transport.NodeClient.
func (c *Client) LeavePool(ctx context.Context, repo transport.RepoID) error {
	_, err := c.ctrl.LeavePool(ctx, &nodev1.LeavePoolRequest{RepoId: int64(repo)})
	return c.wrap("leave pool", err)
}

// DeleteRepo implements transport.NodeClient.
func (c *Client) DeleteRepo(ctx context.Context, repo transport.RepoID) error {
	_, err := c.ctrl.DeleteRepo(ctx, &nodev1.DeleteRepoRequest{RepoId: int64(repo)})
	return c.wrap("delete repo", err)
}

// DeletePool implements transport.NodeClient.
func (c *Client) DeletePool(ctx context.Context, pool int64) error {
	_, err := c.ctrl.DeletePool(ctx, &nodev1.DeletePoolRequest{PoolId: pool})
	return c.wrap("delete pool", err)
}

// Backup implements transport.NodeClient. Like SyncPool it has no default deadline: a full
// bundle of a large repo takes a while.
func (c *Client) Backup(ctx context.Context, req transport.BackupRequest) (transport.BackupResult, error) {
	r, err := c.ctrl.Backup(ctx, &nodev1.BackupRequest{RepoId: int64(req.Repo), OrgId: req.Org,
		ObjectFormat: objectFormatToPB(req.ObjectFormat), Generation: int64(req.Generation), Kind: req.Kind,
		BaseGeneration: int64(req.Base), Exclude: req.Exclude, Dek: req.DEK, Header: req.Header})
	if err != nil {
		return transport.BackupResult{}, c.wrap("backup", err)
	}
	return transport.BackupResult{Key: r.GetKey(), Tips: r.GetTips(), Refs: int(r.GetRefs()), SHA256: r.GetSha256(), Bytes: r.GetBytes()}, nil
}

// Restore implements transport.NodeClient. No default deadline: the chain may be large.
func (c *Client) Restore(ctx context.Context, req transport.RestoreRequest) (transport.RestoreResult, error) {
	pb := &nodev1.RestoreRequest{RepoId: int64(req.Repo), Txid: req.Tx[:], ObjectFormat: objectFormatToPB(req.ObjectFormat), Verify: req.Verify, Rebuild: req.Rebuild}
	for _, b := range req.Bundles {
		pb.Bundles = append(pb.Bundles, &nodev1.RestoreBundle{Url: b.URL, Dek: b.DEK, Aad: b.AAD})
	}
	r, err := c.ctrl.Restore(ctx, pb)
	if err != nil {
		return transport.RestoreResult{}, c.wrap("restore", err)
	}
	var res transport.RestoreResult
	for _, ref := range r.GetRefs() {
		res.Refs = append(res.Refs, transport.BundleRef{Name: ref.GetName(), Target: ref.GetTarget()})
	}
	return res, nil
}

// Prepare implements transport.NodeClient.
func (c *Client) Prepare(ctx context.Context, hdr transport.PrepareHeader) (transport.PackWriter, error) {
	ctx, cancel := context.WithCancel(ctx)
	stream, err := c.bulk.Prepare(ctx)
	if err != nil {
		cancel()
		return nil, c.wrap("prepare", err)
	}
	first := &nodev1.PrepareRequest{Frame: &nodev1.PrepareRequest_Header{Header: prepareHeaderToPB(hdr)}}
	w := &packWriter{c: c, stream: stream, cancel: cancel}
	if err := stream.SendMsg(first); err != nil {
		err = w.sendErr(err)
		cancel()
		return nil, err
	}
	return w, nil
}

type packWriter struct {
	c      *Client
	stream grpc.ClientStreamingClient[nodev1.PrepareRequest, nodev1.PrepareResponse]
	cancel context.CancelFunc
}

func (w *packWriter) Write(p []byte) (int, error) {
	n, err := sendBytes(w.stream, 2, p)
	if err != nil {
		return n, w.sendErr(err)
	}
	return n, nil
}

func (w *packWriter) WriteChunk(ch transport.Chunk) error {
	// Zero copy: each frame is a slice of the chunk holding its own reference, released by
	// the codec once gRPC has written it.
	for data := ch.Bytes(); len(data) > 0; {
		k := min(len(data), MaxFrame)
		ch.Retain()
		if err := w.stream.SendMsg(&outFrame{field: 2, data: data[:k], chunk: ch}); err != nil {
			return w.sendErr(err)
		}
		data = data[k:]
	}
	return nil
}

// sendErr returns the stream's real status: SendMsg reports io.EOF when the server ended the
// stream, and the reason comes from RecvMsg.
func (w *packWriter) sendErr(err error) error {
	if errors.Is(err, io.EOF) {
		_, err = w.stream.CloseAndRecv()
	}
	return w.c.wrap("prepare", err)
}

func (w *packWriter) CloseAndVerify() (transport.Prepared, error) {
	defer w.cancel()
	r, err := w.stream.CloseAndRecv()
	if err != nil {
		return transport.Prepared{}, w.c.wrap("prepare", err)
	}
	return transport.Prepared{SHA256: r.InputSha256, Size: r.Size}, nil
}

func (w *packWriter) Abort() { w.cancel() }

// UploadPack implements transport.NodeClient.
func (c *Client) UploadPack(ctx context.Context, hdr transport.UploadPackHeader) (io.ReadWriteCloser, error) {
	ctx, cancel := context.WithCancel(ctx)
	s, err := c.bulk.UploadPack(ctx)
	if err == nil {
		err = s.SendMsg(&nodev1.UploadPackRequest{Frame: &nodev1.UploadPackRequest_Header{Header: &nodev1.UploadPackHeader{
			RepoId: int64(hdr.Repo), GitProtocol: hdr.GitProtocol, MinGeneration: int64(hdr.MinGeneration), AdvertiseRefs: hdr.AdvertiseRefs, Stateful: hdr.Stateful}}})
	}
	if err != nil {
		err = c.wrap("upload-pack", headerErr(s, err))
		cancel()
		return nil, err
	}
	return &pipe{c: c, op: "upload-pack", s: s, cancel: cancel}, nil
}

// InternalFetch implements transport.NodeClient.
func (c *Client) InternalFetch(ctx context.Context, hdr transport.InternalFetchHeader) (io.ReadWriteCloser, error) {
	ctx, cancel := context.WithCancel(ctx)
	s, err := c.bulk.InternalFetch(ctx)
	if err == nil {
		err = s.SendMsg(&nodev1.InternalFetchRequest{Frame: &nodev1.InternalFetchRequest_Header{Header: &nodev1.InternalFetchHeader{
			RepoId: int64(hdr.Repo), GitProtocol: hdr.GitProtocol, Requester: string(hdr.Requester)}}})
	}
	if err != nil {
		err = c.wrap("internal-fetch", headerErr(s, err))
		cancel()
		return nil, err
	}
	return &pipe{c: c, op: "internal-fetch", s: s, cancel: cancel}, nil
}

// headerErr returns why a stream's header couldn't be sent. SendMsg reports io.EOF when the
// node already ended the stream (it refused the caller, or failed at once); the status comes
// from RecvMsg.
func headerErr(s grpc.ClientStream, err error) error {
	if s == nil || !errors.Is(err, io.EOF) {
		return err
	}
	f := inFrame{field: 1}
	rerr := s.RecvMsg(&f)
	f.free()
	if rerr != nil && !errors.Is(rerr, io.EOF) {
		return rerr
	}
	return err
}

// pipe adapts a bidirectional bulk stream to io.ReadWriteCloser. Close ends the sending side;
// keep reading until io.EOF to get the node's result. Cancel the context to abandon it.
type pipe struct {
	c      *Client
	op     string
	s      grpc.ClientStream
	cancel context.CancelFunc
	in     inFrame
	rest   []byte
	once   sync.Once
}

func (p *pipe) Write(b []byte) (int, error) {
	n, err := sendBytes(p.s, 2, b)
	if err != nil {
		if errors.Is(err, io.EOF) {
			return n, io.ErrClosedPipe
		}
		return n, p.c.wrap(p.op, err)
	}
	return n, nil
}

func (p *pipe) Read(b []byte) (int, error) {
	for len(p.rest) == 0 {
		p.in.free()
		p.in = inFrame{field: 1}
		if err := p.s.RecvMsg(&p.in); err != nil {
			p.cancel()
			if errors.Is(err, io.EOF) {
				return 0, io.EOF
			}
			return 0, p.c.wrap(p.op, err)
		}
		p.rest = p.in.data
	}
	n := copy(b, p.rest)
	p.rest = p.rest[n:]
	return n, nil
}

func (p *pipe) Close() error {
	var err error
	p.once.Do(func() { err = p.s.CloseSend() })
	return err
}
