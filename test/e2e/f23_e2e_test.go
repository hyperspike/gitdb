//go:build e2e

package e2e

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/hyperspike/gitdb/internal/objstore"
)

// F23 on compose: the nodes' credentials (gitdb-node) put under repos/ and nothing more, and
// object lock keeps what they put even from the admin credentials.
func TestF23NodeCredentials(t *testing.T) {
	adminSecret, err := os.ReadFile(getenv("GITDB_E2E_S3_SECRET", "../../deploy/compose/certs/s3-secret"))
	if err != nil {
		t.Skipf("no S3 secret: %v", err)
	}
	nodeSecret, err := os.ReadFile(getenv("GITDB_E2E_S3_NODE_SECRET", "../../deploy/compose/certs/s3-node-secret"))
	if err != nil {
		t.Skipf("no S3 node secret: %v", err)
	}
	cfg := objstore.Config{Endpoint: getenv("GITDB_E2E_S3", "http://127.0.0.1:9000"), Bucket: getenv("GITDB_E2E_S3_BUCKET", "gitdb-backups")}
	adminCfg, nodeCfg := cfg, cfg
	adminCfg.AccessKey, adminCfg.SecretKey = "gitdbadmin", strings.TrimSpace(string(adminSecret))
	nodeCfg.AccessKey, nodeCfg.SecretKey = "gitdb-node", strings.TrimSpace(string(nodeSecret))
	admin, err := objstore.NewS3(adminCfg)
	if err != nil {
		t.Fatal(err)
	}
	node, err := objstore.NewS3(nodeCfg)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	key := fmt.Sprintf("repos/0/backups/e2e-f23-%d.bundle", time.Now().UnixNano())
	if _, _, err := node.Put(ctx, key, strings.NewReader("probe")); err != nil {
		t.Fatalf("node put under repos/: %v", err)
	}
	for what, err := range map[string]error{
		"delete":  node.Delete(ctx, key),
		"put pg/": func() error { _, _, err := node.Put(ctx, "pg/e2e-f23", strings.NewReader("x")); return err }(),
		"get":     func() error { _, err := node.Get(ctx, key); return err }(),
		"list":    func() error { _, err := node.List(ctx, "repos/"); return err }(),
	} {
		if !errors.Is(err, objstore.ErrDenied) {
			t.Errorf("node %s: %v, want ErrDenied", what, err)
		}
	}
	versions, err := admin.Versions(ctx, key)
	if err != nil || len(versions) != 1 {
		t.Fatalf("versions: %v %v", versions, err)
	}
	if err := admin.DeleteVersion(ctx, key, versions[0]); !errors.Is(err, objstore.ErrDenied) {
		t.Errorf("admin deleting a locked version: %v, want ErrDenied", err)
	}
	if err := admin.Delete(ctx, key); err != nil { // a marker: the probe leaves the listing
		t.Errorf("admin delete: %v", err)
	}
}
