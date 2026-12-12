//go:build e2e

package e2e

import (
	"bytes"
	"context"
	"io"
	"math"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/hyperspike/gitdb/internal/objstore"
)

// M4.B3: PostgreSQL's WAL and base backups reach the bucket's pg/ prefix encrypted. A WAL
// segment and a base-backup tar partition are read back: neither is a compressed stream, a
// tar or a WAL page, and both look like random bytes.
func TestPGBackupsEncrypted(t *testing.T) {
	secret, err := os.ReadFile(getenv("GITDB_E2E_S3_SECRET", "../../deploy/compose/certs/s3-secret"))
	if err != nil {
		t.Skipf("no S3 secret: %v", err)
	}
	st, err := objstore.NewS3(objstore.Config{Endpoint: getenv("GITDB_E2E_S3", "http://127.0.0.1:9000"),
		Bucket: getenv("GITDB_E2E_S3_BUCKET", "gitdb-backups"), AccessKey: "gitdbadmin", SecretKey: strings.TrimSpace(string(secret))})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	// The first base backup is taken about 30s after PostgreSQL starts.
	find := func(prefix string, re *regexp.Regexp) string {
		t.Helper()
		for {
			keys, err := st.List(ctx, prefix)
			if err != nil {
				t.Fatal(err)
			}
			for _, k := range keys {
				if re.MatchString(k) {
					return k
				}
			}
			select {
			case <-ctx.Done():
				t.Fatalf("nothing matching %s under %s", re, prefix)
			case <-time.After(5 * time.Second):
			}
		}
	}
	wal := find("pg/wal_005/", regexp.MustCompile(`/[0-9A-F]{24}\.[a-z0-9]+$`))
	part := find("pg/basebackups_005/", regexp.MustCompile(`/tar_partitions/part_\d+\.tar\.[a-z0-9]+$`))
	for _, key := range []string{wal, part} {
		r, err := st.Get(ctx, key)
		if err != nil {
			t.Fatal(err)
		}
		b, err := io.ReadAll(io.LimitReader(r, 1<<20))
		_ = r.Close()
		if err != nil {
			t.Fatal(err)
		}
		for name, magic := range map[string][]byte{"lz4": {0x04, 0x22, 0x4d, 0x18}, "zstd": {0x28, 0xb5, 0x2f, 0xfd},
			"gzip": {0x1f, 0x8b}, "lz4 legacy": {0x02, 0x21, 0x4c, 0x18}} {
			if bytes.HasPrefix(b, magic) {
				t.Errorf("%s starts with the %s magic: stored unencrypted", key, name)
			}
		}
		if len(b) > 262 && string(b[257:262]) == "ustar" {
			t.Errorf("%s is a plain tar", key)
		}
		if h := entropy(b); h < 7.9 {
			t.Errorf("%s: %.2f bits per byte over %d bytes; ciphertext is about 8", key, h, len(b))
		}
		t.Logf("%s: %d bytes sampled, %.3f bits per byte", key, len(b), entropy(b))
	}
}

func entropy(b []byte) float64 {
	var n [256]float64
	for _, c := range b {
		n[c]++
	}
	h := 0.0
	for _, c := range n {
		if c > 0 {
			p := c / float64(len(b))
			h -= p * math.Log2(p)
		}
	}
	return h
}
