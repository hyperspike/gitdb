//go:build integration

package keys

import (
	"context"
	"net/http"
	"os"
	"testing"
	"time"

	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"
)

// TestTransit runs the OrgKEKs conformance test against an OpenBao dev server's Transit engine
// (GITDB_TEST_BAO_IMAGE overrides the image).
func TestTransit(t *testing.T) {
	ctx := context.Background()
	image := "openbao/openbao:2.4.4"
	if v := os.Getenv("GITDB_TEST_BAO_IMAGE"); v != "" {
		image = v
	}
	ctr, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{Started: true,
		ContainerRequest: testcontainers.ContainerRequest{
			Image: image, Cmd: []string{"server", "-dev", "-dev-root-token-id=root", "-dev-listen-address=0.0.0.0:8200"},
			ExposedPorts: []string{"8200/tcp"},
			WaitingFor:   wait.ForHTTP("/v1/sys/health").WithPort("8200/tcp").WithStartupTimeout(time.Minute),
		}})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ctr.Terminate(ctx) }()
	host, _ := ctr.Host(ctx)
	port, _ := ctr.MappedPort(ctx, "8200/tcp")
	addr := "http://" + host + ":" + port.Port()
	tr := NewTransit(addr, "", "root")
	// Mount Transit: a sys call, outside the mount the client is for.
	sys := &Transit{addr: tr.addr, mount: "sys", token: "root", hc: tr.hc}
	if err := sys.call(ctx, http.MethodPost, "mounts/transit", map[string]any{"type": "transit"}, nil); err != nil {
		t.Fatal(err)
	}
	testOrgKEKs(t, tr)
}
