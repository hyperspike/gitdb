package keys

import (
	"bufio"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
)

// KEK is a key-encryption key: a named key in a key store that wraps data-encryption keys
// (design §11.8). Implementations: a local file (compose and tests); OpenBao/Vault Transit and
// AWS KMS arrive in M4.
type KEK interface {
	// Ref names the key: a Transit key name, a KMS key ARN, or "file:<path>".
	Ref() string
	// Wrap encrypts plaintext under the current key version, bound to aad.
	Wrap(ctx context.Context, plaintext, aad []byte) (wrapped []byte, version int, err error)
	// Unwrap decrypts with the given key version. It fails if aad differs from Wrap's.
	Unwrap(ctx context.Context, wrapped, aad []byte, version int) ([]byte, error)
}

// ErrUnknownVersion means the KEK has no such version: it was never created, or was destroyed
// (design §11.10, crypto-shredding).
var ErrUnknownVersion = errors.New("keys: unknown KEK version")

// FileKEK is a KEK whose versions are 256-bit AES keys in a local file, one per line:
//
//	v1 <base64 key>
//	v2 <base64 key>
//
// The highest version wraps; every listed version unwraps. It is for compose and tests only:
// the key sits on the same disk as the data.
type FileKEK struct {
	ref     string
	mu      sync.RWMutex
	aeads   map[int]cipher.AEAD
	current int
}

// LoadFileKEK reads a key file. The file must not be accessible by others; its group may read
// it, as a Kubernetes Secret mounted 0440 under the pod's fsGroup is (M4.X1's rule).
func LoadFileKEK(path string) (*FileKEK, error) {
	st, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if st.Mode().Perm()&0o007 != 0 {
		return nil, fmt.Errorf("keys: %s is accessible by others (mode %v); chmod o-rwx it", path, st.Mode().Perm())
	}
	f, err := os.Open(path) // #nosec G304 -- the path is operator configuration
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	k := &FileKEK{ref: "file:" + path, aeads: map[int]cipher.AEAD{}}
	sc := bufio.NewScanner(f)
	for line := 1; sc.Scan(); line++ {
		text := strings.TrimSpace(sc.Text())
		if text == "" || strings.HasPrefix(text, "#") {
			continue
		}
		v, key, ok := strings.Cut(text, " ")
		n, err := strconv.Atoi(strings.TrimPrefix(v, "v"))
		if !ok || !strings.HasPrefix(v, "v") || err != nil || n < 1 {
			return nil, fmt.Errorf("keys: %s:%d: want \"v<n> <base64 key>\"", path, line)
		}
		raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(key))
		if err != nil || len(raw) != 32 {
			return nil, fmt.Errorf("keys: %s:%d: key must be 32 bytes of base64", path, line)
		}
		if _, dup := k.aeads[n]; dup {
			return nil, fmt.Errorf("keys: %s:%d: duplicate version v%d", path, line, n)
		}
		if k.aeads[n], err = newWrapAEAD(raw); err != nil {
			return nil, err
		}
		k.current = max(k.current, n)
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	if k.current == 0 {
		return nil, fmt.Errorf("keys: %s has no keys", path)
	}
	return k, nil
}

// GenerateFileKEK writes a new key file with one random version, mode 0600. It refuses to
// overwrite an existing file.
func GenerateFileKEK(path string) error {
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600) // #nosec G304 -- operator path
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(f, "v1 %s\n", base64.StdEncoding.EncodeToString(key))
	return errors.Join(err, f.Close())
}

// newWrapAEAD returns AES-256-GCM that generates its own random nonce, the FIPS 140-3 approved
// form (design §11.8: a GOFIPS140 build needs no second code path).
func newWrapAEAD(key []byte) (cipher.AEAD, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCMWithRandomNonce(block)
}

// Ref implements KEK.
func (k *FileKEK) Ref() string { return k.ref }

// Wrap implements KEK.
func (k *FileKEK) Wrap(_ context.Context, plaintext, aad []byte) ([]byte, int, error) {
	k.mu.RLock()
	defer k.mu.RUnlock()
	// #nosec G407 -- NewGCMWithRandomNonce generates the nonce; Seal requires a nil one.
	return k.aeads[k.current].Seal(nil, nil, plaintext, aad), k.current, nil
}

// Unwrap implements KEK.
func (k *FileKEK) Unwrap(_ context.Context, wrapped, aad []byte, version int) ([]byte, error) {
	k.mu.RLock()
	a, ok := k.aeads[version]
	k.mu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("%w: v%d of %s", ErrUnknownVersion, version, k.ref)
	}
	pt, err := a.Open(nil, nil, wrapped, aad)
	if err != nil {
		return nil, fmt.Errorf("keys: unwrap with v%d: %w", version, err)
	}
	return pt, nil
}
