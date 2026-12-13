package testcluster

import (
	"fmt"
	"sync"
	"testing"

	"github.com/hyperspike/gitdb/internal/certs"
	"github.com/hyperspike/gitdb/internal/certs/certstest"
	"github.com/hyperspike/gitdb/internal/transport"
	tgrpc "github.com/hyperspike/gitdb/internal/transport/grpc"
)

// pki issues every service its mTLS certificate, so the cluster runs internal gRPC as
// production does: TLS 1.3, node identities checked by callers and the callers' roles checked
// per RPC by nodes (M4.X1).
type pki struct {
	t   testing.TB
	ca  *certstest.CA
	dir string

	mu    sync.Mutex
	files map[certs.Identity]certs.Files
}

func newPKI(t testing.TB) *pki {
	t.Helper()
	ca, err := certstest.NewCA("testcluster CA")
	if err != nil {
		t.Fatal(err)
	}
	return &pki{t: t, ca: ca, dir: t.TempDir(), files: map[certs.Identity]certs.Files{}}
}

// filesFor issues id's certificate once and returns its files.
func (p *pki) filesFor(id certs.Identity) certs.Files {
	p.mu.Lock()
	defer p.mu.Unlock()
	if f, ok := p.files[id]; ok {
		return f
	}
	f, err := p.ca.Write(p.dir, certstest.Cert{ID: id})
	if err != nil {
		p.t.Fatalf("testcluster: issue %s: %v", id, err)
	}
	p.files[id] = f
	return f
}

// env is the GITDB_TLS_* settings of a service holding id.
func (p *pki) env(id certs.Identity) []string {
	f := p.filesFor(id)
	return []string{"GITDB_TLS_CA_FILE=" + f.CAFile, "GITDB_TLS_CERT_FILE=" + f.CertFile, "GITDB_TLS_KEY_FILE=" + f.KeyFile}
}

// client returns dial options presenting id.
func (p *pki) client(id certs.Identity, o tgrpc.ClientOptions) tgrpc.ClientOptions {
	f := p.filesFor(id)
	creds, err := tgrpc.ClientTLS(tgrpc.TLSFiles{CAFile: f.CAFile, CertFile: f.CertFile, KeyFile: f.KeyFile})
	if err != nil {
		p.t.Fatalf("testcluster: client TLS for %s: %v", id, err)
	}
	o.TLS = creds
	return o
}

// ClientAs dials a node directly as a service of role ("reconciler", "admin", ...), for tests
// of calls the routers don't make, or of what a role may not do. The client is closed when the
// test ends; the cluster's faults don't apply to it.
func (c *Cluster) ClientAs(role certs.Role, id transport.NodeID) transport.NodeClient {
	c.t.Helper()
	c.mu.Lock()
	n := c.nodes[id]
	c.mu.Unlock()
	if n == nil {
		c.t.Fatalf("testcluster: no node %s", id)
	}
	o := c.pki.client(certs.Identity{Role: role, Name: fmt.Sprintf("test-%s", role)}, tgrpc.ClientOptions{})
	cl, err := tgrpc.Dial(transport.NodeAddr{ID: id, ControlAddr: n.ctlAddr, BulkAddr: n.bulkAddr}, o)
	if err != nil {
		c.t.Fatal(err)
	}
	c.t.Cleanup(func() { _ = cl.Close() })
	return cl
}
