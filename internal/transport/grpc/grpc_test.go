package grpc_test

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"io"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hyperspike/gitdb/internal/node"
	"github.com/hyperspike/gitdb/internal/transport"
	tgrpc "github.com/hyperspike/gitdb/internal/transport/grpc"
)

// --- test certificates -------------------------------------------------------------------

func writePEM(t *testing.T, path, typ string, der []byte) {
	t.Helper()
	if err := os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: typ, Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
}

// genCerts writes a CA and one certificate per name (server and client auth, SAN 127.0.0.1).
func genCerts(t *testing.T, names ...string) map[string]tgrpc.TLSFiles {
	t.Helper()
	dir := t.TempDir()
	caKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	caTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "test CA"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	caCert, _ := x509.ParseCertificate(caDER)
	caFile := filepath.Join(dir, "ca.pem")
	writePEM(t, caFile, "CERTIFICATE", caDER)

	out := map[string]tgrpc.TLSFiles{}
	for i, n := range names {
		key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		tmpl := &x509.Certificate{
			SerialNumber: big.NewInt(int64(i + 2)), Subject: pkix.Name{CommonName: n},
			NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
			DNSNames: []string{n}, IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1)}, KeyUsage: x509.KeyUsageDigitalSignature,
			ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
		}
		der, err := x509.CreateCertificate(rand.Reader, tmpl, caCert, &key.PublicKey, caKey)
		if err != nil {
			t.Fatal(err)
		}
		kder, _ := x509.MarshalECPrivateKey(key)
		f := tgrpc.TLSFiles{CAFile: caFile, CertFile: filepath.Join(dir, n+".pem"), KeyFile: filepath.Join(dir, n+"-key.pem")}
		writePEM(t, f.CertFile, "CERTIFICATE", der)
		writePEM(t, f.KeyFile, "EC PRIVATE KEY", kder)
		out[n] = f
	}
	return out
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
	certs := genCerts(t, "n1", "router")
	stub := node.NewStub("n1")
	c := dial(t, startNode(t, "n1", stub, certs["n1"]), certs["router"], 2*time.Second)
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
	if err := c.RunMaintenance(cx, 8, transport.MaintGeometricRepack, 0); err != nil {
		t.Fatal(err)
	}
	for _, open := range []func() (io.ReadWriteCloser, error){
		func() (io.ReadWriteCloser, error) {
			return c.UploadPack(cx, transport.UploadPackHeader{Repo: 7, GitProtocol: "version=2"})
		},
		func() (io.ReadWriteCloser, error) {
			return c.InternalFetch(cx, transport.InternalFetchHeader{Repo: 7, Requester: "n2"})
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
	certs := genCerts(t, "node")
	other := genCerts(t, "router") // signed by a different CA
	n := startNode(t, "n1", node.NewStub("n1"), certs["node"])
	c := dial(t, n, other["router"], time.Second)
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
	certs := genCerts(t, "n1", "n2", "router")
	n := startNode(t, "n1", node.NewStub("n1"), certs["n2"])
	c := dial(t, n, certs["router"], time.Second)
	if _, err := c.Apply(ctx(t), 1, 1); err == nil {
		t.Fatal("apply succeeded against a node presenting n2's certificate as n1")
	}
}

// slowNode blocks control RPCs until the context ends.
type slowNode struct{ *node.Stub }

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
