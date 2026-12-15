package keys

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"testing"
)

func testKEK(t *testing.T) (*FileKEK, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "kek")
	if err := GenerateFileKEK(path); err != nil {
		t.Fatal(err)
	}
	k, err := LoadFileKEK(path)
	if err != nil {
		t.Fatal(err)
	}
	return k, path
}

func seal(t *testing.T, k KEK, pt, aad []byte) ([]byte, *Header) {
	t.Helper()
	var buf bytes.Buffer
	w, h, err := Encrypt(context.Background(), &buf, k, aad)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write(pt); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes(), h
}

func open(k KEK, ct, aad []byte) ([]byte, error) {
	r, _, err := Decrypt(context.Background(), bytes.NewReader(ct), k, aad)
	if err != nil {
		return nil, err
	}
	return io.ReadAll(r)
}

func random(t *testing.T, n int) []byte {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return b
}

var aad = []byte("org=1|repo=2|gen=3|full")

func TestRoundTrip(t *testing.T) {
	k, _ := testKEK(t)
	for _, n := range []int{0, 1, ChunkSize - 1, ChunkSize, ChunkSize + 1, 3 * ChunkSize, 3*ChunkSize + 7} {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			pt := random(t, n)
			ct, h := seal(t, k, pt, aad)
			if h.KEKVersion != 1 || len(h.WrappedDEK) == 0 || h.KEKRef != k.Ref() {
				t.Errorf("header = %+v", h)
			}
			got, err := open(k, ct, aad)
			if err != nil || !bytes.Equal(got, pt) {
				t.Fatalf("round trip: %d bytes, %v", len(got), err)
			}
		})
	}
}

// Every way of damaging the ciphertext is an error, never short or wrong plaintext.
func TestTamper(t *testing.T) {
	k, _ := testKEK(t)
	pt := random(t, 3*ChunkSize+100)
	ct, h := seal(t, k, pt, aad)
	hlen := len(h.raw)
	chunk := ChunkSize + tagSize

	cases := map[string]func() ([]byte, []byte){
		"flip a header byte (kek version)": func() ([]byte, []byte) {
			c := bytes.Clone(ct)
			c[hlen-noncePrefix-len(h.WrappedDEK)-3] ^= 1
			return c, aad
		},
		"flip a nonce prefix byte": func() ([]byte, []byte) { c := bytes.Clone(ct); c[hlen-1] ^= 1; return c, aad },
		"flip a body byte":         func() ([]byte, []byte) { c := bytes.Clone(ct); c[hlen+chunk+5] ^= 1; return c, aad },
		"flip a tag byte":          func() ([]byte, []byte) { c := bytes.Clone(ct); c[len(c)-1] ^= 1; return c, aad },
		"truncate the last chunk":  func() ([]byte, []byte) { return ct[:hlen+3*chunk], aad },
		"truncate mid chunk":       func() ([]byte, []byte) { return ct[:hlen+chunk+100], aad },
		"drop everything but the header": func() ([]byte, []byte) {
			return ct[:hlen], aad
		},
		"swap two chunks": func() ([]byte, []byte) {
			c := bytes.Clone(ct)
			a, b := c[hlen:hlen+chunk], c[hlen+chunk:hlen+2*chunk]
			tmp := bytes.Clone(a)
			copy(a, b)
			copy(b, tmp)
			return c, aad
		},
		"append a chunk": func() ([]byte, []byte) {
			return append(bytes.Clone(ct), ct[hlen:hlen+chunk]...), aad
		},
		"append a byte":          func() ([]byte, []byte) { return append(bytes.Clone(ct), 0), aad },
		"wrong aad (other repo)": func() ([]byte, []byte) { return ct, []byte("org=1|repo=9|gen=3|full") },
	}
	for name, mk := range cases {
		t.Run(name, func(t *testing.T) {
			c, a := mk()
			got, err := open(k, c, a)
			if err == nil {
				t.Fatalf("accepted (%d bytes)", len(got))
			}
		})
	}
}

func TestWrongKEK(t *testing.T) {
	k1, _ := testKEK(t)
	k2, _ := testKEK(t)
	ct, _ := seal(t, k1, []byte("hello"), aad)
	if _, err := open(k2, ct, aad); err == nil {
		t.Fatal("decrypted with another KEK")
	}
}

// Rotation: a new version wraps, old envelopes still open; removing a version (shredding)
// makes its envelopes unreadable.
func TestRotationAndShredding(t *testing.T) {
	k, path := testKEK(t)
	old, _ := seal(t, k, []byte("before"), aad)

	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	fmt.Fprintf(f, "v2 %s\n", base64.StdEncoding.EncodeToString(random(t, 32)))
	_ = f.Close()
	k2, err := LoadFileKEK(path)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := open(k2, old, aad); err != nil || string(got) != "before" {
		t.Fatalf("old envelope after rotation: %q, %v", got, err)
	}
	newer, h := seal(t, k2, []byte("after"), aad)
	if h.KEKVersion != 2 {
		t.Fatalf("new envelope uses v%d, want v2", h.KEKVersion)
	}

	data, _ := os.ReadFile(path)
	lines := bytes.SplitAfter(data, []byte("\n"))
	if err := os.WriteFile(path, lines[1], 0o600); err != nil { // keep only v2
		t.Fatal(err)
	}
	k3, err := LoadFileKEK(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := open(k3, old, aad); !errors.Is(err, ErrUnknownVersion) {
		t.Fatalf("v1 envelope after shredding v1: %v, want ErrUnknownVersion", err)
	}
	if got, err := open(k3, newer, aad); err != nil || string(got) != "after" {
		t.Fatalf("v2 envelope: %q, %v", got, err)
	}
}

func TestFileKEKChecks(t *testing.T) {
	_, path := testKEK(t)
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadFileKEK(path); err == nil {
		t.Error("world-readable key file accepted")
	}
	if err := os.Chmod(path, 0o440); err != nil { // a Secret mounted under fsGroup
		t.Fatal(err)
	}
	if _, err := LoadFileKEK(path); err != nil {
		t.Errorf("group-readable key file refused: %v", err)
	}
	if err := GenerateFileKEK(path); err == nil {
		t.Error("GenerateFileKEK overwrote an existing file")
	}
	bad := filepath.Join(t.TempDir(), "bad")
	for _, content := range []string{"", "v1 notbase64!\n", "v1 " + base64.StdEncoding.EncodeToString(make([]byte, 16)) + "\n", "x1 AAAA\n"} {
		if err := os.WriteFile(bad, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := LoadFileKEK(bad); err == nil {
			t.Errorf("accepted key file %q", content)
		}
	}
}

func TestWrapSecret(t *testing.T) {
	k, _ := testKEK(t)
	ctx := context.Background()
	secret := random(t, 32)
	blob, err := WrapSecret(ctx, k, secret, RouterKeyAAD("k1"))
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(blob, secret) {
		t.Fatal("blob contains the plaintext")
	}
	got, err := UnwrapSecret(ctx, k, blob, RouterKeyAAD("k1"))
	if err != nil || !bytes.Equal(got, secret) {
		t.Fatalf("unwrap: %v", err)
	}
	if _, err := UnwrapSecret(ctx, k, blob, RouterKeyAAD("k2")); err == nil {
		t.Error("blob unwrapped for another kid")
	}
	other, _ := testKEK(t)
	if _, err := UnwrapSecret(ctx, other, blob, RouterKeyAAD("k1")); err == nil {
		t.Error("blob unwrapped by another KEK")
	}
	for _, bad := range [][]byte{nil, []byte("GDBK"), blob[:10], append([]byte("XXXX"), blob[4:]...)} {
		if _, err := UnwrapSecret(ctx, k, bad, RouterKeyAAD("k1")); err == nil {
			t.Errorf("accepted %x", bad)
		}
	}
}

func TestSealEncryptWith(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "kek")
	if err := GenerateFileKEK(path); err != nil {
		t.Fatal(err)
	}
	kek, err := LoadFileKEK(path)
	if err != nil {
		t.Fatal(err)
	}
	aad := BundleAAD(1, 2, 3, "full")
	dek, header, h, err := Seal(ctx, kek, aad)
	if err != nil {
		t.Fatal(err)
	}
	var ct bytes.Buffer
	w, err := EncryptWith(&ct, dek, header, aad)
	if err != nil {
		t.Fatal(err)
	}
	msg := bytes.Repeat([]byte("bundle bytes "), 100000)
	_, _ = w.Write(msg)
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	r, h2, err := Decrypt(ctx, bytes.NewReader(ct.Bytes()), kek, aad)
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(r)
	if err != nil || !bytes.Equal(got, msg) {
		t.Fatalf("round trip: %d bytes, %v", len(got), err)
	}
	if h2.KEKVersion != h.KEKVersion || !bytes.Equal(h2.WrappedDEK, h.WrappedDEK) {
		t.Fatal("header changed")
	}
	if _, _, err := Decrypt(ctx, bytes.NewReader(ct.Bytes()), kek, BundleAAD(1, 9, 3, "full")); err == nil {
		t.Fatal("a bundle decrypted as another repo's")
	}
}
