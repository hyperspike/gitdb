//go:build integration

package objstore_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"github.com/hyperspike/gitdb/internal/objstore"
	"github.com/hyperspike/gitdb/internal/objstore/s3test"
)

var srv *s3test.Server

func TestMain(m *testing.M) {
	s, err := s3test.Start(context.Background())
	if err != nil {
		panic(err)
	}
	srv = s
	code := m.Run()
	s.Close()
	os.Exit(code)
}

func TestS3(t *testing.T) {
	ctx := context.Background()
	st, err := objstore.NewS3(srv.Bucket(t))
	if err != nil {
		t.Fatal(err)
	}
	for _, size := range []int{0, 1000, 5 << 20, 12<<20 + 7} { // empty, one part, exactly one part, three parts
		data := make([]byte, size)
		_, _ = rand.Read(data)
		key := "repos/1/backups/x-" + string(rune('a'+size%26))
		sum, n, err := st.Put(ctx, key, bytes.NewReader(data))
		if err != nil {
			t.Fatalf("put %d: %v", size, err)
		}
		if n != int64(size) || sum != sha256.Sum256(data) {
			t.Fatalf("put %d: size %d, sum mismatch %v", size, n, sum != sha256.Sum256(data))
		}
		r, err := st.Get(ctx, key)
		if err != nil {
			t.Fatal(err)
		}
		got, _ := io.ReadAll(r)
		_ = r.Close()
		if !bytes.Equal(got, data) {
			t.Fatalf("get %d: %d bytes back", size, len(got))
		}
	}
	keys, err := st.List(ctx, "repos/1/")
	if err != nil || len(keys) != 4 {
		t.Fatalf("list: %v %v", keys, err)
	}
	if err := st.Delete(ctx, keys[0]); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Get(ctx, keys[0]); !errors.Is(err, objstore.ErrNotFound) {
		t.Fatalf("get after delete: %v", err)
	}

	// A presigned URL reads the object without credentials.
	if _, _, err := st.Put(ctx, "repos/3/signed", strings.NewReader("hello")); err != nil {
		t.Fatal(err)
	}
	u, err := st.PresignGet(ctx, "repos/3/signed", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.Get(u) // #nosec G107 -- the test's own presigned URL
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != 200 || string(body) != "hello" {
		t.Fatalf("presigned GET: %s %q", resp.Status, body)
	}

	// A source that fails after two parts: the multipart upload is aborted, no object.
	bad := io.MultiReader(io.LimitReader(rand.Reader, 40<<20), iotest.ErrReader(errors.New("source broke")))
	if _, _, err := st.Put(ctx, "repos/2/broken", bad); err == nil {
		t.Fatal("put of a failing source succeeded")
	}
	if _, err := st.Get(ctx, "repos/2/broken"); !errors.Is(err, objstore.ErrNotFound) {
		t.Fatalf("object after a failed put: %v", err)
	}
}

// F23 at the store: in a bucket set up by InitBucket, node credentials put (single and
// multipart) under repos/ and nothing else: no read, list, delete, or write elsewhere. With
// admin credentials a delete only adds a marker; object lock refuses to delete the version,
// which stays readable.
func TestLockedBucket(t *testing.T) {
	ctx := context.Background()
	adminCfg, nodeCfg := srv.LockedBucket(t, 1)
	admin, err := objstore.NewS3(adminCfg)
	if err != nil {
		t.Fatal(err)
	}
	node, err := objstore.NewS3(nodeCfg)
	if err != nil {
		t.Fatal(err)
	}
	big := make([]byte, 6<<20) // past the 5 MiB part size: multipart
	if _, err := rand.Read(big); err != nil {
		t.Fatal(err)
	}
	for key, body := range map[string][]byte{"repos/1/backups/a.bundle": []byte("bundle"), "repos/1/backups/b.bundle": big} {
		if _, _, err := node.Put(ctx, key, bytes.NewReader(body)); err != nil {
			t.Fatalf("node put %s: %v", key, err)
		}
	}
	denied := func(what string, err error) {
		t.Helper()
		if !errors.Is(err, objstore.ErrDenied) {
			t.Errorf("node %s: %v, want ErrDenied", what, err)
		}
	}
	_, _, err = node.Put(ctx, "pg/wal", strings.NewReader("x"))
	denied("put outside its prefixes", err)
	_, err = node.Get(ctx, "repos/1/backups/a.bundle")
	denied("get", err)
	_, err = node.List(ctx, "repos/")
	denied("list", err)
	denied("delete", node.Delete(ctx, "repos/1/backups/a.bundle"))

	const key = "repos/1/backups/a.bundle"
	versions, err := admin.Versions(ctx, key)
	if err != nil || len(versions) != 1 {
		t.Fatalf("versions of %s: %v %v", key, versions, err)
	}
	if err := admin.DeleteVersion(ctx, key, versions[0]); !errors.Is(err, objstore.ErrDenied) {
		t.Fatalf("deleting a locked version: %v, want ErrDenied", err)
	}
	if err := admin.Delete(ctx, key); err != nil {
		t.Fatalf("delete (a marker): %v", err)
	}
	if _, err := admin.Get(ctx, key); !errors.Is(err, objstore.ErrNotFound) {
		t.Fatalf("get after the delete marker: %v", err)
	}
	r, err := admin.GetVersion(ctx, key, versions[0])
	if err != nil {
		t.Fatalf("the locked version after the marker: %v", err)
	}
	defer func() { _ = r.Close() }()
	if b, _ := io.ReadAll(r); string(b) != "bundle" {
		t.Fatalf("locked version reads %q", b)
	}
}
