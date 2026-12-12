package testcluster

import (
	"context"
	"os"
	"path/filepath"
	"sync"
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
	cfg := s3Srv.Bucket(c.t)
	secret := filepath.Join(c.t.TempDir(), "s3-secret")
	if err := os.WriteFile(secret, []byte(cfg.SecretKey), 0o600); err != nil {
		c.t.Fatal(err)
	}
	c.kekDir = filepath.Join(c.t.TempDir(), "keks")
	c.backupEnv = []string{"GITDB_OBJECT_STORE_ENDPOINT=" + cfg.Endpoint, "GITDB_OBJECT_STORE_BUCKET=" + cfg.Bucket,
		"GITDB_OBJECT_STORE_ACCESS_KEY=" + cfg.AccessKey, "GITDB_OBJECT_STORE_SECRET_KEY_FILE=" + secret}
	var err error
	if c.objects, err = objstore.NewS3(cfg); err != nil {
		c.t.Fatal(err)
	}
}

// Objects is the cluster's object store, with full rights (Options.Backups).
func (c *Cluster) Objects() objstore.Store { return c.objects }

// OrgKEKs is the reconciler's per-org KEK store (Options.Backups).
func (c *Cluster) OrgKEKs() keys.OrgKEKs { return &keys.FileOrgKEKs{Dir: c.kekDir} }
