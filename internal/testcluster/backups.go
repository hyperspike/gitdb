package testcluster

import (
	"context"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hyperspike/gitdb/internal/keys"
	"github.com/hyperspike/gitdb/internal/objstore"
	"github.com/hyperspike/gitdb/internal/objstore/s3test"
)

// The S3 server is started on the first cluster that asks for backups and shared by the test
// package; testcontainers' reaper removes it when the process exits.
var (
	s3Once sync.Once
	s3Srv  *s3test.Server
	s3Err  error
)

// setupBackups gives the cluster a fresh bucket and a KEK directory: nodes put through the
// object store settings, the reconciler seals with file KEKs.
func (c *Cluster) setupBackups() {
	c.t.Helper()
	s3Once.Do(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
		defer cancel()
		s3Srv, s3Err = s3test.Start(ctx)
	})
	if s3Err != nil {
		c.t.Fatalf("s3: %v", s3Err)
	}
	admin := s3Srv.Bucket(c.t)
	node := admin
	if c.opts.ObjectLock {
		admin, node = s3Srv.LockedBucket(c.t, 1)
	}
	c.s3proxy = newTCPProxy(c.t, strings.TrimPrefix(strings.TrimPrefix(admin.Endpoint, "http://"), "https://"))
	env := func(cfg objstore.Config) []string {
		secret := filepath.Join(c.t.TempDir(), "s3-secret")
		if err := os.WriteFile(secret, []byte(cfg.SecretKey), 0o600); err != nil {
			c.t.Fatal(err)
		}
		return []string{"GITDB_OBJECT_STORE_ENDPOINT=http://" + c.s3proxy.Addr(), "GITDB_OBJECT_STORE_BUCKET=" + cfg.Bucket,
			"GITDB_OBJECT_STORE_ACCESS_KEY=" + cfg.AccessKey, "GITDB_OBJECT_STORE_SECRET_KEY_FILE=" + secret}
	}
	c.backupEnv, c.reconcilerS3 = env(node), env(admin)
	c.kekDir = filepath.Join(c.t.TempDir(), "keks")
	var err error
	if c.objects, err = objstore.NewS3(admin); err != nil {
		c.t.Fatal(err)
	}
	if c.nodeObjects, err = objstore.NewS3(node); err != nil {
		c.t.Fatal(err)
	}
}

// Objects is the cluster's object store with the reconciler's (admin) credentials, straight to
// the server: ObjectStoreDown doesn't affect it (Options.Backups).
func (c *Cluster) Objects() *objstore.S3 { return c.objects }

// NodeObjects is the object store with the nodes' credentials, write-only under
// Options.ObjectLock.
func (c *Cluster) NodeObjects() *objstore.S3 { return c.nodeObjects }

// OrgKEKs is the reconciler's per-org KEK store (Options.Backups).
func (c *Cluster) OrgKEKs() keys.OrgKEKs { return &keys.FileOrgKEKs{Dir: c.kekDir} }

// ObjectStoreDown cuts the services off from the object store (F21): new connections are
// reset and open ones closed. The test's own Objects() goes direct and keeps working.
func (c *Cluster) ObjectStoreDown(down bool) { c.s3proxy.SetDown(down) }

// tcpProxy forwards to upstream until SetDown(true).
type tcpProxy struct {
	ln       net.Listener
	upstream string
	mu       sync.Mutex
	down     bool
	conns    map[net.Conn]bool
}

func newTCPProxy(t testing.TB, upstream string) *tcpProxy {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p := &tcpProxy{ln: ln, upstream: upstream, conns: map[net.Conn]bool{}}
	t.Cleanup(func() { _ = ln.Close(); p.SetDown(true) })
	go p.serve()
	return p
}

func (p *tcpProxy) Addr() string { return p.ln.Addr().String() }

func (p *tcpProxy) SetDown(down bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.down = down
	if down {
		for c := range p.conns {
			_ = c.Close()
		}
		clear(p.conns)
	}
}

func (p *tcpProxy) serve() {
	for {
		in, err := p.ln.Accept()
		if err != nil {
			return
		}
		go p.forward(in)
	}
}

func (p *tcpProxy) forward(in net.Conn) {
	p.mu.Lock()
	down := p.down
	p.mu.Unlock()
	if down {
		_ = in.Close()
		return
	}
	out, err := net.Dial("tcp", p.upstream)
	if err != nil {
		_ = in.Close()
		return
	}
	p.mu.Lock()
	p.conns[in], p.conns[out] = true, true
	p.mu.Unlock()
	go func() { _, _ = io.Copy(out, in); _ = out.Close() }()
	_, _ = io.Copy(in, out)
	_ = in.Close()
	p.mu.Lock()
	delete(p.conns, in)
	delete(p.conns, out)
	p.mu.Unlock()
}
