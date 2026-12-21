package grpc_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/hyperspike/gitdb/internal/certs"
	"github.com/hyperspike/gitdb/internal/certs/certstest"
	"github.com/hyperspike/gitdb/internal/node"
	"github.com/hyperspike/gitdb/internal/transport"
	tgrpc "github.com/hyperspike/gitdb/internal/transport/grpc"
)

// --- test certificates -------------------------------------------------------------------

// genCerts writes a CA and one certificate per identity, each "role/name" (e.g. "node/n1"),
// and returns their files keyed by that string.
func genCerts(t *testing.T, ids ...string) map[string]tgrpc.TLSFiles {
	t.Helper()
	ca, dir := newCA(t)
	out := map[string]tgrpc.TLSFiles{}
	for _, s := range ids {
		role, name, _ := strings.Cut(s, "/")
		out[s] = issue(t, ca, dir, certstest.Cert{ID: certs.Identity{Role: certs.Role(role), Name: name}})
	}
	return out
}

func newCA(t *testing.T) (*certstest.CA, string) {
	t.Helper()
	ca, err := certstest.NewCA("test CA")
	if err != nil {
		t.Fatal(err)
	}
	return ca, t.TempDir()
}

func issue(t *testing.T, ca *certstest.CA, dir string, c certstest.Cert) tgrpc.TLSFiles {
	t.Helper()
	f, err := ca.Write(dir, c)
	if err != nil {
		t.Fatal(err)
	}
	return tgrpc.TLSFiles{CAFile: f.CAFile, CertFile: f.CertFile, KeyFile: f.KeyFile}
}

// --- a node on two loopback listeners ------------------------------------------------------

type testNode struct {
	addr transport.NodeAddr
	srv  *tgrpc.Server
}

func startNode(t *testing.T, id string, h transport.NodeServer, files tgrpc.TLSFiles) testNode {
	t.Helper()
	opts := tgrpc.ServerOptions{BulkStreamWindow: 16 << 20, BulkConnWindow: 64 << 20}
	if !files.Empty() {
		creds, err := tgrpc.ServerTLS(files)
		if err != nil {
			t.Fatal(err)
		}
		opts.TLS = creds
	}
	ctl, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	bulk, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := tgrpc.NewServer(h, opts)
	done := make(chan struct{})
	go func() { _ = srv.Serve(ctl, bulk); close(done) }()
	t.Cleanup(func() { srv.Stop(); <-done })
	return testNode{
		addr: transport.NodeAddr{ID: transport.NodeID(id), ControlAddr: ctl.Addr().String(), BulkAddr: bulk.Addr().String()},
		srv:  srv,
	}
}

func dial(t *testing.T, n testNode, files tgrpc.TLSFiles, timeout time.Duration) transport.NodeClient {
	t.Helper()
	o := tgrpc.ClientOptions{ControlTimeout: timeout, BulkStreamWindow: 16 << 20, BulkConnWindow: 64 << 20}
	if !files.Empty() {
		creds, err := tgrpc.ClientTLS(files)
		if err != nil {
			t.Fatal(err)
		}
		o.TLS = creds
	}
	c, err := tgrpc.Dial(n.addr, o)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

func ctx(t *testing.T) context.Context {
	c, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	t.Cleanup(cancel)
	return c
}

// --- tests ---------------------------------------------------------------------------------

// Every RPC round-trips over mTLS, and the stub records it.
func TestRoundTripEveryRPC(t *testing.T) {
	files := genCerts(t, "node/n1", "node/n2", "router/r1", "reconciler/rc1")
	stub := node.NewStub("n1")
	n := startNode(t, "n1", stub, files["node/n1"])
	c := dial(t, n, files["router/r1"], 2*time.Second)
	rc := dial(t, n, files["reconciler/rc1"], 2*time.Second)
	peer := dial(t, n, files["node/n2"], 2*time.Second)
	cx := ctx(t)
	tx := transport.TxID{1, 2, 3}

	w, err := c.Prepare(cx, transport.PrepareHeader{Repo: 7, Tx: tx, Commands: []transport.Command{{Name: "refs/heads/main", New: bytes.Repeat([]byte{1}, 20)}}, ObjectFormat: "sha1"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write([]byte("PACK")); err != nil {
		t.Fatal(err)
	}
	p, err := w.CloseAndVerify()
	if want := sha256.Sum256([]byte("PACK")); err != nil || p.Size != 4 || !bytes.Equal(p.SHA256, want[:]) {
		t.Fatalf("prepare: %+v, %v", p, err)
	}
	if _, err := c.RunHooks(cx, transport.HookRequest{Repo: 7, Tx: tx, ProtectionLevel: "standard"}); err != nil {
		t.Fatal(err)
	}
	if err := c.Promote(cx, 7, tx); err != nil {
		t.Fatal(err)
	}
	if err := c.Promote(cx, 7, tx); err != nil { // a duplicate succeeds
		t.Fatalf("duplicate promote: %v", err)
	}
	if g, err := c.Apply(cx, 7, 3); err != nil || g != 3 {
		t.Fatalf("apply: %d, %v", g, err)
	}
	if g, err := c.Apply(cx, 7, 2); err != nil || g != 3 { // fenced: never regresses
		t.Fatalf("stale apply: %d, %v", g, err)
	}
	if g, err := c.Heal(cx, 7, 5, "n2"); err != nil || g != 5 {
		t.Fatalf("heal: %d, %v", g, err)
	}
	if err := c.Abort(cx, 7, transport.TxID{9}); err != nil {
		t.Fatalf("abort unknown: %v", err)
	}
	if err := c.CreateRepo(cx, 8, "sha256", 0); err != nil {
		t.Fatal(err)
	}
	if err := rc.RunMaintenance(cx, 8, transport.MaintGeometricRepack, 0); err != nil {
		t.Fatal(err)
	}
	for _, open := range []func() (io.ReadWriteCloser, error){
		func() (io.ReadWriteCloser, error) {
			return c.UploadPack(cx, transport.UploadPackHeader{Repo: 7, GitProtocol: "version=2"})
		},
		func() (io.ReadWriteCloser, error) {
			return peer.InternalFetch(cx, transport.InternalFetchHeader{Repo: 7, Requester: "n2"})
		},
	} {
		rw, err := open()
		if err != nil {
			t.Fatal(err)
		}
		msg := []byte("0014command=ls-refs\n0000")
		if _, err := rw.Write(msg); err != nil {
			t.Fatal(err)
		}
		if err := rw.Close(); err != nil {
			t.Fatal(err)
		}
		got, err := io.ReadAll(rw)
		if err != nil || !bytes.Equal(got, msg) {
			t.Fatalf("echo: %q, %v", got, err)
		}
	}

	var methods []string
	for _, call := range stub.Calls() {
		methods = append(methods, call.Method)
	}
	want := []string{"Prepare", "RunHooks", "Promote", "Promote", "Apply", "Apply", "Heal", "Abort", "CreateRepo", "RunMaintenance", "UploadPack", "InternalFetch"}
	if len(methods) != len(want) {
		t.Fatalf("calls = %v, want %v", methods, want)
	}
	for i := range want {
		if methods[i] != want[i] {
			t.Fatalf("calls = %v, want %v", methods, want)
		}
	}
}

// A client without a certificate from the CA is refused.
func TestMTLSRequired(t *testing.T) {
	files := genCerts(t, "node/n1")
	other := genCerts(t, "router/r1") // signed by a different CA
	n := startNode(t, "n1", node.NewStub("n1"), files["node/n1"])
	c := dial(t, n, other["router/r1"], time.Second)
	if _, err := c.Apply(ctx(t), 1, 1); err == nil {
		t.Fatal("apply succeeded with a certificate from another CA")
	}
}

// Writes of any size fit under gRPC's message limit: Write, WriteChunk and the echo stream
// split them into frames of at most MaxFrame. (Found by the dev cluster: io.Copy from a
// bytes.Reader hands Write the whole buffer.)
func TestLargeWrites(t *testing.T) {
	c := dial(t, startNode(t, "n1", node.NewStub("n1"), tgrpc.TLSFiles{}), tgrpc.TLSFiles{}, time.Second)
	cx := ctx(t)
	big := make([]byte, 9<<20+17)
	for i := range big {
		big[i] = "abcdefghijklmnopqrstuvw"[i%23]
	}
	sum := sha256.Sum256(big)

	w, err := c.Prepare(cx, transport.PrepareHeader{Repo: 1})
	if err != nil {
		t.Fatal(err)
	}
	if n, err := w.Write(big); err != nil || n != len(big) {
		t.Fatalf("write: %d, %v", n, err)
	}
	if p, err := w.CloseAndVerify(); err != nil || !bytes.Equal(p.SHA256, sum[:]) {
		t.Fatalf("prepare via Write: %v", err)
	}

	var live atomic.Int64
	ch := &testChunk{b: big, live: &live}
	w, err = c.Prepare(cx, transport.PrepareHeader{Repo: 1})
	if err != nil {
		t.Fatal(err)
	}
	if err := w.WriteChunk(ch); err != nil {
		t.Fatal(err)
	}
	if p, err := w.CloseAndVerify(); err != nil || !bytes.Equal(p.SHA256, sum[:]) {
		t.Fatalf("prepare via WriteChunk: %v", err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for live.Load() != 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if n := live.Load(); n != 0 {
		t.Fatalf("%d chunk references never released", n)
	}

	rw, err := c.UploadPack(cx, transport.UploadPackHeader{Repo: 1})
	if err != nil {
		t.Fatal(err)
	}
	errc := make(chan error, 1)
	go func() {
		_, err := rw.Write(big)
		errc <- errors.Join(err, rw.Close())
	}()
	got, err := io.ReadAll(rw)
	if err != nil || !bytes.Equal(got, big) || <-errc != nil {
		t.Fatalf("echo: %d bytes, %v", len(got), err)
	}
}

// A node serving another node's certificate is refused: the router checks the node ID, not
// the address it dialed.
func TestNodeIdentityChecked(t *testing.T) {
	files := genCerts(t, "node/n1", "node/n2", "router/r1")
	n := startNode(t, "n1", node.NewStub("n1"), files["node/n2"])
	c := dial(t, n, files["router/r1"], time.Second)
	if _, err := c.Apply(ctx(t), 1, 1); err == nil {
		t.Fatal("apply succeeded against a node presenting n2's certificate as n1")
	}
}

// slowNode blocks control RPCs until the context ends; RunHooks takes hookDelay.
type slowNode struct{ *node.Stub }

const hookDelay = 300 * time.Millisecond

func (s slowNode) RunHooks(ctx context.Context, req transport.HookRequest) (transport.HookResult, error) {
	select {
	case <-time.After(hookDelay):
		return s.Stub.RunHooks(ctx, req)
	case <-ctx.Done():
		return transport.HookResult{}, ctx.Err()
	}
}

func (s slowNode) Apply(ctx context.Context, _ transport.RepoID, _ transport.Generation) (transport.Generation, error) {
	<-ctx.Done()
	return 0, ctx.Err()
}

// Every control call has a deadline (control_rpc_timeout), surfaced as ErrUnavailable.
func TestControlDeadline(t *testing.T) {
	n := startNode(t, "n1", slowNode{node.NewStub("n1")}, tgrpc.TLSFiles{})
	c := dial(t, n, tgrpc.TLSFiles{}, 100*time.Millisecond)
	start := time.Now()
	_, err := c.Apply(ctx(t), 1, 1)
	if !errors.Is(err, transport.ErrUnavailable) {
		t.Fatalf("err = %v, want ErrUnavailable", err)
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("took %v, want about 100ms", d)
	}
	// RunHooks goes by the caller's deadline (hook_timeout), not the control timeout; with none
	// it gets the control timeout.
	hctx, cancel := context.WithTimeout(ctx(t), 10*hookDelay)
	defer cancel()
	if _, err := c.RunHooks(hctx, transport.HookRequest{Repo: 1, Tx: transport.TxID{1}}); err != nil {
		t.Fatalf("hooks slower than the control timeout, within the caller's: %v", err)
	}
	if _, err := c.RunHooks(context.Background(), transport.HookRequest{Repo: 1, Tx: transport.TxID{1}}); !errors.Is(err, transport.ErrUnavailable) {
		t.Fatalf("hooks with no deadline: %v, want the control timeout", err)
	}
}

func TestUnreachableIsUnavailable(t *testing.T) {
	l, _ := net.Listen("tcp", "127.0.0.1:0")
	addr := l.Addr().String()
	_ = l.Close()
	c, err := tgrpc.Dial(transport.NodeAddr{ID: "gone", ControlAddr: addr, BulkAddr: addr}, tgrpc.ClientOptions{ControlTimeout: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	if _, err := c.Apply(ctx(t), 1, 1); !errors.Is(err, transport.ErrUnavailable) {
		t.Fatalf("err = %v, want ErrUnavailable", err)
	}
}

// testChunk counts references so the test can check the codec releases every one.
type testChunk struct {
	b    []byte
	refs atomic.Int32
	live *atomic.Int64
}

func (c *testChunk) Bytes() []byte { return c.b }
func (c *testChunk) Retain()       { c.refs.Add(1); c.live.Add(1) }
func (c *testChunk) Release() {
	if c.refs.Add(-1) < 0 {
		panic("chunk released too often")
	}
	c.live.Add(-1)
}

// M0.6 done-when: a 1 GiB Prepare stream reaches 3 nodes with matching hashes. Chunks go out
// through WriteChunk, so this also checks the zero-copy path releases every reference.
func TestPrepare1GiBToThreeNodes(t *testing.T) {
	size := 1 << 30
	if testing.Short() {
		size = 64 << 20
	}
	const chunk = 1 << 20
	var clients []transport.NodeClient
	for _, id := range []string{"n1", "n2", "n3"} {
		clients = append(clients, dial(t, startNode(t, id, node.NewStub(transport.NodeID(id)), tgrpc.TLSFiles{}), tgrpc.TLSFiles{}, time.Second))
	}
	cx := ctx(t)
	var writers []transport.PackWriter
	for _, c := range clients {
		w, err := c.Prepare(cx, transport.PrepareHeader{Repo: 1, Tx: transport.TxID{7}})
		if err != nil {
			t.Fatal(err)
		}
		writers = append(writers, w)
	}

	// One sender goroutine per replica, as the tee will run them.
	var live atomic.Int64
	queues := make([]chan *testChunk, len(writers))
	var wg sync.WaitGroup
	errs := make([]error, len(writers))
	for i, w := range writers {
		queues[i] = make(chan *testChunk, 8)
		wg.Go(func() {
			for c := range queues[i] {
				if errs[i] == nil {
					errs[i] = w.WriteChunk(c)
				}
				c.Release()
			}
		})
	}
	h := sha256.New()
	buf := make([]byte, chunk)
	for i := range buf {
		buf[i] = byte(i * 7)
	}
	for off := 0; off < size; off += chunk {
		buf[0] = byte(off >> 20) // vary the content
		c := &testChunk{b: append(make([]byte, 0, chunk), buf...), live: &live}
		h.Write(c.b)
		for _, q := range queues {
			c.Retain()
			q <- c
		}
	}
	for _, q := range queues {
		close(q)
	}
	wg.Wait()
	want := h.Sum(nil)
	for i, w := range writers {
		if errs[i] != nil {
			t.Fatalf("node %d: %v", i, errs[i])
		}
		p, err := w.CloseAndVerify()
		if err != nil || p.Size != int64(size) || !bytes.Equal(p.SHA256, want) {
			t.Fatalf("node %d: %d bytes, hash match %v, %v", i, p.Size, bytes.Equal(p.SHA256, want), err)
		}
	}
	deadline := time.Now().Add(5 * time.Second)
	for live.Load() != 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if n := live.Load(); n != 0 {
		t.Fatalf("%d chunk references never released", n)
	}
}

// A failing node's error reaches the writer; a cancelled Prepare doesn't hang.
type failingPrepare struct{ *node.Stub }

func (failingPrepare) Prepare(context.Context, transport.PrepareHeader, io.Reader) (transport.Prepared, error) {
	return transport.Prepared{}, errors.New("index-pack: bad object")
}

func TestPrepareErrors(t *testing.T) {
	c := dial(t, startNode(t, "n1", failingPrepare{node.NewStub("n1")}, tgrpc.TLSFiles{}), tgrpc.TLSFiles{}, time.Second)
	w, err := c.Prepare(ctx(t), transport.PrepareHeader{Repo: 1, Tx: transport.TxID{1}})
	if err != nil {
		t.Fatal(err)
	}
	var werr error
	for range 100 { // the server may end the stream while we're still sending
		if _, werr = w.Write(make([]byte, 1<<16)); werr != nil {
			break
		}
	}
	_, err = w.CloseAndVerify()
	for _, e := range []error{werr, err} {
		if e != nil && !bytes.Contains([]byte(e.Error()), []byte("bad object")) {
			t.Errorf("error lost the node's reason: %v", e)
		}
	}
	if err == nil {
		t.Fatal("CloseAndVerify succeeded")
	}

	w, err = c.Prepare(ctx(t), transport.PrepareHeader{Repo: 1, Tx: transport.TxID{2}})
	if err != nil {
		t.Fatal(err)
	}
	w.Abort()
	if _, err := w.CloseAndVerify(); err == nil {
		t.Fatal("aborted Prepare verified")
	}
}

// --- registry ------------------------------------------------------------------------------

type fakeClient struct {
	transport.NodeClient
	addr   transport.NodeAddr
	closed atomic.Bool
}

func (f *fakeClient) ID() transport.NodeID { return f.addr.ID }
func (f *fakeClient) Close() error         { f.closed.Store(true); return nil }

func TestRegistry(t *testing.T) {
	var nodes []transport.NodeAddr
	var dialed []*fakeClient
	reg := transport.NewRegistry(
		func(context.Context) ([]transport.NodeAddr, error) { return nodes, nil },
		func(a transport.NodeAddr) (transport.NodeClient, error) {
			if a.ID == "bad" {
				return nil, errors.New("no route")
			}
			f := &fakeClient{addr: a}
			dialed = append(dialed, f)
			return f, nil
		})
	cx := ctx(t)

	nodes = []transport.NodeAddr{{ID: "n1", ControlAddr: "a"}, {ID: "n2", ControlAddr: "b"}}
	if err := reg.Refresh(cx); err != nil {
		t.Fatal(err)
	}
	if ids := reg.IDs(); len(ids) != 2 || ids[0] != "n1" || ids[1] != "n2" {
		t.Fatalf("ids = %v", ids)
	}
	if err := reg.Refresh(cx); err != nil || len(dialed) != 2 {
		t.Fatalf("unchanged refresh redialed: %d dials, %v", len(dialed), err)
	}

	nodes = []transport.NodeAddr{{ID: "n1", ControlAddr: "a2"}, {ID: "bad"}}
	if err := reg.Refresh(cx); err == nil {
		t.Fatal("dial failure not reported")
	}
	if !dialed[0].closed.Load() || !dialed[1].closed.Load() {
		t.Fatal("changed or removed node's client not closed")
	}
	c, err := reg.Get("n1")
	if err != nil || c.(*fakeClient).addr.ControlAddr != "a2" {
		t.Fatalf("n1 not redialed at its new address: %v", err)
	}
	if _, err := reg.Get("n2"); !errors.Is(err, transport.ErrUnknownNode) {
		t.Fatalf("removed node: %v", err)
	}
	if err := reg.Close(); err != nil || len(reg.IDs()) != 0 {
		t.Fatalf("close: %v", err)
	}
}

// Each role may call only its own RPCs (M4.X1): a node can't apply or delete on another node,
// a router can't take backups, gitdb-admin can only read.
func TestRolesPerRPC(t *testing.T) {
	files := genCerts(t, "node/n1", "node/n2", "router/r1", "reconciler/rc1", "admin/ops")
	n := startNode(t, "n1", node.NewStub("n1"), files["node/n1"])
	cx := ctx(t)
	denied := func(t *testing.T, what string, err error) {
		t.Helper()
		if status.Code(errors.Unwrap(err)) != codes.PermissionDenied && status.Code(err) != codes.PermissionDenied {
			t.Errorf("%s: err = %v, want PermissionDenied", what, err)
		}
	}
	allowed := func(t *testing.T, what string, err error) {
		t.Helper()
		if err != nil {
			t.Errorf("%s: %v", what, err)
		}
	}
	stream := func(c transport.NodeClient, fetch bool, requester transport.NodeID) error {
		var rw io.ReadWriteCloser
		var err error
		if fetch {
			rw, err = c.InternalFetch(cx, transport.InternalFetchHeader{Repo: 7, Requester: requester})
		} else {
			rw, err = c.UploadPack(cx, transport.UploadPackHeader{Repo: 7, GitProtocol: "version=2"})
		}
		if err != nil {
			return err
		}
		_ = rw.Close()
		_, err = io.ReadAll(rw)
		return err
	}

	router := dial(t, n, files["router/r1"], time.Second)
	allowed(t, "router apply", func() error { _, err := router.Apply(cx, 1, 1); return err }())
	allowed(t, "router upload-pack", stream(router, false, ""))
	denied(t, "router maintenance", router.RunMaintenance(cx, 1, transport.MaintGeometricRepack, 0))
	_, err := router.Backup(cx, transport.BackupRequest{Repo: 1})
	denied(t, "router backup", err)
	denied(t, "router internal fetch", stream(router, true, "r1"))

	rec := dial(t, n, files["reconciler/rc1"], time.Second)
	allowed(t, "reconciler maintenance", rec.RunMaintenance(cx, 1, transport.MaintGeometricRepack, 0))
	_, err = rec.RunHooks(cx, transport.HookRequest{Repo: 1, Tx: transport.TxID{1}})
	denied(t, "reconciler hooks", err)
	denied(t, "reconciler upload-pack", stream(rec, false, ""))

	peer := dial(t, n, files["node/n2"], time.Second)
	allowed(t, "node internal fetch as itself", stream(peer, true, "n2"))
	denied(t, "node internal fetch as another node", stream(peer, true, "n3"))
	_, err = peer.Apply(cx, 1, 1)
	denied(t, "node apply", err)
	denied(t, "node delete", peer.DeleteRepo(cx, 1))
	denied(t, "node promote", peer.Promote(cx, 1, transport.TxID{1}))

	admin := dial(t, n, files["admin/ops"], time.Second)
	allowed(t, "admin upload-pack", stream(admin, false, ""))
	denied(t, "admin delete", admin.DeleteRepo(cx, 1))
}

// A client certificate from the CA without a gitdb identity is refused at the handshake.
func TestIdentityRequired(t *testing.T) {
	ca, dir := newCA(t)
	n := startNode(t, "n1", node.NewStub("n1"), issue(t, ca, dir, certstest.Cert{ID: certs.Identity{Role: certs.RoleNode, Name: "n1"}}))
	c := dial(t, n, issue(t, ca, dir, certstest.Cert{DNSNames: []string{"router"}}), time.Second)
	if _, err := c.Apply(ctx(t), 1, 1); err == nil {
		t.Fatal("apply succeeded with a certificate that names no identity")
	}
}

// Certificates and the CA bundle rotate without a restart (M4.X1): the three-pass CA rotation
// of docs/ops/keys-and-certificates.md, run against one node and one client whose credentials
// are built once. Each pass rewrites files only; new connections pick them up.
func TestRotationWithoutRestart(t *testing.T) {
	oldCA, dir := newCA(t)
	nodeFiles := issue(t, oldCA, dir, certstest.Cert{ID: certs.Identity{Role: certs.RoleNode, Name: "n1"}})
	routerFiles := issue(t, oldCA, dir, certstest.Cert{ID: certs.Identity{Role: certs.RoleRouter, Name: "r1"}})
	// Separate bundle files, so each side's pass is visible on its own.
	nodeFiles.CAFile, routerFiles.CAFile = filepath.Join(dir, "node-ca.pem"), filepath.Join(dir, "router-ca.pem")
	writeFile(t, nodeFiles.CAFile, oldCA.PEM)
	writeFile(t, routerFiles.CAFile, oldCA.PEM)
	nodeFiles.CheckEvery, routerFiles.CheckEvery = time.Millisecond, time.Millisecond
	reloads := 0
	routerFiles.OnReload = func() { reloads++ }

	n := startNode(t, "n1", node.NewStub("n1"), nodeFiles)
	creds, err := tgrpc.ClientTLS(routerFiles)
	if err != nil {
		t.Fatal(err)
	}
	apply := func(t *testing.T) error {
		t.Helper()
		c, err := tgrpc.Dial(n.addr, tgrpc.ClientOptions{TLS: creds, ControlTimeout: time.Second})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = c.Close() }()
		time.Sleep(5 * time.Millisecond) // past CheckEvery
		_, err = c.Apply(ctx(t), 1, 1)
		return err
	}
	if err := apply(t); err != nil {
		t.Fatal(err)
	}

	newCA, err := certstest.NewCA("new CA")
	if err != nil {
		t.Fatal(err)
	}
	reissue := func(t *testing.T, ca *certstest.CA, f tgrpc.TLSFiles, id certs.Identity) {
		t.Helper()
		cp, kp, err := ca.Issue(certstest.Cert{ID: id})
		if err != nil {
			t.Fatal(err)
		}
		writeFile(t, f.CertFile, cp)
		writeFile(t, f.KeyFile, kp)
	}
	// A node certificate from the new CA isn't trusted before pass 1.
	reissue(t, newCA, nodeFiles, certs.Identity{Role: certs.RoleNode, Name: "n1"})
	if err := apply(t); err == nil {
		t.Fatal("router trusted a node certificate from a CA not yet in its bundle")
	}
	reissue(t, oldCA, nodeFiles, certs.Identity{Role: certs.RoleNode, Name: "n1"})

	// Pass 1: both bundles hold both CAs.
	both := append(append([]byte(nil), oldCA.PEM...), newCA.PEM...)
	writeFile(t, nodeFiles.CAFile, both)
	writeFile(t, routerFiles.CAFile, both)
	if err := apply(t); err != nil {
		t.Fatalf("pass 1: %v", err)
	}
	// Pass 2: every certificate is reissued by the new CA.
	reissue(t, newCA, nodeFiles, certs.Identity{Role: certs.RoleNode, Name: "n1"})
	reissue(t, newCA, routerFiles, certs.Identity{Role: certs.RoleRouter, Name: "r1"})
	if err := apply(t); err != nil {
		t.Fatalf("pass 2: %v", err)
	}
	// Pass 3: the old CA leaves the bundles.
	writeFile(t, nodeFiles.CAFile, newCA.PEM)
	writeFile(t, routerFiles.CAFile, newCA.PEM)
	if err := apply(t); err != nil {
		t.Fatalf("pass 3: %v", err)
	}
	if reloads < 3 {
		t.Errorf("router reloaded %d times, want at least 3", reloads)
	}
	// And a certificate from the old CA is no longer accepted.
	reissue(t, oldCA, routerFiles, certs.Identity{Role: certs.RoleRouter, Name: "r1"})
	if err := apply(t); err == nil {
		t.Fatal("node accepted a router certificate from the retired CA")
	}
}

func writeFile(t *testing.T, path string, b []byte) {
	t.Helper()
	// Write and rename, as cert-manager and agents do, so a reader never sees half a file.
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, path); err != nil {
		t.Fatal(err)
	}
}
