package keys

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/kms"
)

// testOrgKEKs is what every OrgKEKs backend must do: keys per org, made on demand, bound to
// associated data, rotated with old versions still unwrapping, and gone when destroyed.
func testOrgKEKs(t *testing.T, s OrgKEKs) {
	t.Helper()
	ctx := context.Background()
	if _, err := s.For(ctx, 7, false); !errors.Is(err, ErrNoKEK) {
		t.Fatalf("For without create on a new org: %v, want ErrNoKEK", err)
	}
	k7, err := s.For(ctx, 7, true)
	if err != nil {
		t.Fatal(err)
	}
	k8, err := s.For(ctx, 8, true)
	if err != nil {
		t.Fatal(err)
	}
	if k7.Ref() == k8.Ref() {
		t.Fatalf("orgs 7 and 8 share KEK %s", k7.Ref())
	}
	dek := []byte("0123456789abcdef0123456789abcdef")
	w1, v1, err := k7.Wrap(ctx, dek, []byte("aad-1"))
	if err != nil {
		t.Fatal(err)
	}
	if got, err := k7.Unwrap(ctx, w1, []byte("aad-1"), v1); err != nil || !bytes.Equal(got, dek) {
		t.Fatalf("unwrap: %q %v", got, err)
	}
	if _, err := k7.Unwrap(ctx, w1, []byte("aad-2"), v1); err == nil {
		t.Fatal("unwrap with other associated data succeeded")
	}
	if _, err := k8.Unwrap(ctx, w1, []byte("aad-1"), v1); err == nil {
		t.Fatal("org 8's KEK unwrapped org 7's DEK")
	}
	if err := s.Rotate(ctx, 7); err != nil {
		t.Fatal(err)
	}
	k7, err = s.For(ctx, 7, false)
	if err != nil {
		t.Fatal(err)
	}
	w2, v2, err := k7.Wrap(ctx, dek, []byte("aad-1"))
	if err != nil {
		t.Fatal(err)
	}
	if v2 < v1 {
		t.Fatalf("version went from %d to %d on rotation", v1, v2)
	}
	for _, c := range []struct {
		w []byte
		v int
	}{{w1, v1}, {w2, v2}} {
		if got, err := k7.Unwrap(ctx, c.w, []byte("aad-1"), c.v); err != nil || !bytes.Equal(got, dek) {
			t.Fatalf("unwrap v%d after rotation: %v", c.v, err)
		}
	}
	if err := s.Destroy(ctx, 7); err != nil {
		t.Fatal(err)
	}
	if _, err := s.For(ctx, 7, false); !errors.Is(err, ErrNoKEK) {
		t.Fatalf("For after destroy: %v, want ErrNoKEK", err)
	}
	if err := s.Destroy(ctx, 7); err != nil {
		t.Fatalf("destroying twice: %v", err)
	}
	w8, v8, _ := k8.Wrap(ctx, dek, []byte("x"))
	if got, err := k8.Unwrap(ctx, w8, []byte("x"), v8); err != nil || !bytes.Equal(got, dek) {
		t.Fatalf("org 8 after org 7's destroy: %v", err)
	}
}

func TestFileOrgKEKs(t *testing.T) {
	s, err := ParseOrgKEKs(context.Background(), "file:"+t.TempDir()+"/keys", "")
	if err != nil {
		t.Fatal(err)
	}
	testOrgKEKs(t, s)
}

func TestKMS(t *testing.T) {
	f := newFakeKMS()
	srv := httptest.NewServer(f)
	defer srv.Close()
	c := kms.New(kms.Options{Region: "us-east-1", BaseEndpoint: aws.String(srv.URL),
		Credentials: credentials.NewStaticCredentialsProvider("k", "s", "")})
	testOrgKEKs(t, NewKMSClient(c, ""))
	if f.pending == 0 {
		t.Fatal("destroy didn't schedule the key's deletion")
	}
}

// fakeKMS speaks the part of KMS's JSON protocol KMS uses. Rotation is a no-op, as for real
// KMS from the caller's point of view.
type fakeKMS struct {
	mu      sync.Mutex
	aliases map[string]string // alias -> key id
	keys    map[string]cipher.AEAD
	n       int
	pending int
}

func newFakeKMS() *fakeKMS {
	return &fakeKMS{aliases: map[string]string{}, keys: map[string]cipher.AEAD{}}
}

func (f *fakeKMS) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var in map[string]any
	b, _ := io.ReadAll(r.Body)
	_ = json.Unmarshal(b, &in)
	op := strings.TrimPrefix(r.Header.Get("X-Amz-Target"), "TrentService.")
	str := func(k string) string { s, _ := in[k].(string); return s }
	resolve := func(id string) (string, bool) {
		if strings.HasPrefix(id, "alias/") {
			id = f.aliases[id]
		}
		_, ok := f.keys[id]
		return id, ok
	}
	reply := func(v any) {
		w.Header().Set("Content-Type", "application/x-amz-json-1.1")
		_ = json.NewEncoder(w).Encode(v)
	}
	fail := func(code string) {
		w.Header().Set("Content-Type", "application/x-amz-json-1.1")
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]string{"__type": code, "message": code})
	}
	ctxAAD := func() []byte {
		m, _ := in["EncryptionContext"].(map[string]any)
		b, _ := json.Marshal(m)
		return b
	}
	switch op {
	case "DescribeKey":
		id, ok := resolve(str("KeyId"))
		if !ok {
			fail("NotFoundException")
			return
		}
		reply(map[string]any{"KeyMetadata": map[string]any{"KeyId": id}})
	case "CreateKey":
		f.n++
		id := fmt.Sprintf("key-%d", f.n)
		key := make([]byte, 32)
		_, _ = rand.Read(key)
		blk, _ := aes.NewCipher(key)
		f.keys[id], _ = cipher.NewGCMWithRandomNonce(blk)
		reply(map[string]any{"KeyMetadata": map[string]any{"KeyId": id}})
	case "CreateAlias":
		f.aliases[str("AliasName")] = str("TargetKeyId")
		reply(map[string]any{})
	case "DeleteAlias":
		delete(f.aliases, str("AliasName"))
		reply(map[string]any{})
	case "ScheduleKeyDeletion":
		delete(f.keys, str("KeyId"))
		f.pending++
		reply(map[string]any{})
	case "RotateKeyOnDemand":
		reply(map[string]any{})
	case "Encrypt":
		id, ok := resolve(str("KeyId"))
		if !ok {
			fail("NotFoundException")
			return
		}
		pt, _ := base64.StdEncoding.DecodeString(str("Plaintext"))
		ct := append([]byte(id+":"), f.keys[id].Seal(nil, nil, pt, ctxAAD())...) // #nosec G407 -- NewGCMWithRandomNonce makes its own nonce
		reply(map[string]any{"CiphertextBlob": ct, "KeyId": id})
	case "Decrypt":
		ct, _ := base64.StdEncoding.DecodeString(str("CiphertextBlob"))
		id, rest, _ := strings.Cut(string(ct), ":")
		if want, ok := resolve(str("KeyId")); !ok || want != id {
			fail("NotFoundException")
			return
		}
		pt, err := f.keys[id].Open(nil, nil, []byte(rest), ctxAAD())
		if err != nil {
			fail("InvalidCiphertextException")
			return
		}
		reply(map[string]any{"Plaintext": pt, "KeyId": id})
	default:
		fail("UnsupportedOperationException")
	}
}
