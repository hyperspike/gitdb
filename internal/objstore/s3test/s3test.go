// Package s3test runs an S3-compatible store (versitygw, as in compose) for tests: one
// container per test package and a fresh bucket for each test.
package s3test

import (
	"context"
	"fmt"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"

	"github.com/hyperspike/gitdb/internal/objstore"
)

// DefaultImage is the versitygw image tests use unless GITDB_TEST_S3_IMAGE overrides it.
const DefaultImage = "versity/versitygw:v1.12.0"

// Root credentials of the test server.
const (
	AccessKey = "gitdbtest"
	SecretKey = "gitdb-test-secret" // #nosec G101 -- a throwaway test container's root secret
)

// Server is a running versitygw container.
type Server struct {
	ctr      testcontainers.Container
	Endpoint string
	seq      atomic.Int64
}

// Start runs the container.
func Start(ctx context.Context) (*Server, error) {
	image := DefaultImage
	if v := os.Getenv("GITDB_TEST_S3_IMAGE"); v != "" {
		image = v
	}
	ctr, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{Started: true,
		ContainerRequest: testcontainers.ContainerRequest{
			Image:        image,
			Entrypoint:   []string{"sh", "-c"},
			Cmd:          []string{"mkdir -p /data/buckets /data/versions && exec versitygw posix --versioning-dir /data/versions /data/buckets"},
			Env:          map[string]string{"ROOT_ACCESS_KEY": AccessKey, "ROOT_SECRET_KEY": SecretKey},
			ExposedPorts: []string{"7070/tcp"},
			WaitingFor:   wait.ForListeningPort("7070/tcp").WithStartupTimeout(time.Minute),
		}})
	if err != nil {
		return nil, fmt.Errorf("s3test: start %s: %w", image, err)
	}
	host, err := ctr.Host(ctx)
	if err != nil {
		_ = ctr.Terminate(ctx)
		return nil, err
	}
	port, err := ctr.MappedPort(ctx, "7070/tcp")
	if err != nil {
		_ = ctr.Terminate(ctx)
		return nil, err
	}
	return &Server{ctr: ctr, Endpoint: fmt.Sprintf("http://%s:%s", host, port.Port())}, nil
}

// Close stops the container.
func (s *Server) Close() { _ = s.ctr.Terminate(context.Background()) }

// Bucket makes a fresh bucket for t and returns its config.
func (s *Server) Bucket(t testing.TB) objstore.Config {
	t.Helper()
	name := strings.ToLower(fmt.Sprintf("t%d-%d", time.Now().UnixNano()%1e9, s.seq.Add(1)))
	cfg := objstore.Config{Endpoint: s.Endpoint, Bucket: name, AccessKey: AccessKey, SecretKey: SecretKey, PartSize: 5 << 20}
	st, err := objstore.NewS3(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.EnsureBucket(context.Background()); err != nil {
		t.Fatal(err)
	}
	return cfg
}
