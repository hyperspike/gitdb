// Package s3test runs an S3-compatible store (versitygw, as in compose) for tests: one
// container per test package and a fresh bucket for each test.
package s3test

import (
	"context"
	"fmt"
	"io"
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
			Cmd:          []string{"mkdir -p /data/buckets /data/versions /data/iam && exec versitygw --iam-dir /data/iam posix --versioning-dir /data/versions /data/buckets"},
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

// LockedBucket makes a bucket set up as production's (design §9.1): object lock in
// compliance mode with retentionDays, and a node user that may only put under repos/ and
// pools/. admin has the root credentials, as the reconciler does; node has the node's.
func (s *Server) LockedBucket(t testing.TB, retentionDays int32) (admin, node objstore.Config) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	admin = objstore.Config{Endpoint: s.Endpoint, AccessKey: AccessKey, SecretKey: SecretKey, PartSize: 5 << 20,
		Bucket: strings.ToLower(fmt.Sprintf("l%d-%d", time.Now().UnixNano()%1e9, s.seq.Add(1)))}
	node = admin
	node.AccessKey, node.SecretKey = "node-"+admin.Bucket, "node-secret-"+admin.Bucket
	code, out, err := s.ctr.Exec(ctx, []string{"versitygw", "admin", "-a", AccessKey, "-s", SecretKey,
		"--er", "http://127.0.0.1:7070", "create-user", "--access", node.AccessKey, "--secret", node.SecretKey, "--role", "user"})
	if err != nil || code != 0 {
		msg, _ := io.ReadAll(out)
		t.Fatalf("s3test: create node user: %d %v %s", code, err, msg)
	}
	st, err := objstore.NewS3(admin)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.InitBucket(ctx, retentionDays, []string{node.AccessKey}); err != nil {
		t.Fatal(err)
	}
	return admin, node
}
