package keys

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
)

// OrgKEKs is the per-org KEK store for backup bundles (design §11.8): one named key per org,
// created on the org's first backup, rotated every kek_rotation and destroyed when the org is
// erased (crypto-shredding, §11.10). Backends: a directory of key files (compose and tests),
// OpenBao/Vault Transit, and AWS KMS.
type OrgKEKs interface {
	// For returns org's KEK. With create it makes the key if the org has none; without, a
	// missing key is ErrNoKEK.
	For(ctx context.Context, org int64, create bool) (KEK, error)
	// Rotate adds a new key version, which wraps from then on; older versions still unwrap.
	Rotate(ctx context.Context, org int64) error
	// Destroy deletes every version of org's key. Nothing it wrapped can be unwrapped again.
	Destroy(ctx context.Context, org int64) error
}

// ErrNoKEK means the org has no KEK: it never had a backup, or its key was destroyed.
var ErrNoKEK = errors.New("keys: org has no KEK")

// OrgKEKName is the key name an org's KEK has in a key store.
func OrgKEKName(org int64) string { return "gitdb-org-" + strconv.FormatInt(org, 10) }

// FileOrgKEKs keeps each org's KEK in <dir>/gitdb-org-<id>.kek. For compose and tests only.
type FileOrgKEKs struct {
	Dir string
	mu  sync.Mutex
}

func (f *FileOrgKEKs) path(org int64) string { return filepath.Join(f.Dir, OrgKEKName(org)+".kek") }

// For implements OrgKEKs.
func (f *FileOrgKEKs) For(_ context.Context, org int64, create bool) (KEK, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	p := f.path(org)
	k, err := LoadFileKEK(p)
	if errors.Is(err, os.ErrNotExist) {
		if !create {
			return nil, fmt.Errorf("%w: org %d", ErrNoKEK, org)
		}
		if err := GenerateFileKEK(p); err != nil {
			return nil, err
		}
		k, err = LoadFileKEK(p)
	}
	return k, err
}

// Rotate implements OrgKEKs.
func (f *FileOrgKEKs) Rotate(_ context.Context, org int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	p := f.path(org)
	k, err := LoadFileKEK(p)
	if errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("%w: org %d", ErrNoKEK, org)
	}
	if err != nil {
		return err
	}
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		return err
	}
	fh, err := os.OpenFile(p, os.O_APPEND|os.O_WRONLY, 0o600) // #nosec G304 -- our own key path
	if err != nil {
		return err
	}
	w := bufio.NewWriter(fh)
	_, err = fmt.Fprintf(w, "v%d %s\n", k.current+1, base64.StdEncoding.EncodeToString(key))
	return errors.Join(err, w.Flush(), fh.Sync(), fh.Close())
}

// Destroy implements OrgKEKs.
func (f *FileOrgKEKs) Destroy(_ context.Context, org int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	err := os.Remove(f.path(org))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

// ParseOrgKEKs builds an OrgKEKs from a kek_store setting:
//
//	file:<dir>                    key files in dir (compose and tests)
//	transit:<url>[#<mount>]       OpenBao/Vault Transit at url, mount "transit" by default;
//	                              the token is read from tokenFile
//	kms:<region>[#<alias prefix>] AWS KMS, one key per org under alias/<prefix><id>
//	                              (default prefix "gitdb-org-"); credentials from the AWS chain
func ParseOrgKEKs(ctx context.Context, spec, tokenFile string) (OrgKEKs, error) {
	kind, rest, ok := strings.Cut(spec, ":")
	if !ok || rest == "" {
		return nil, fmt.Errorf("keys: kek_store %q: want a file, transit or kms prefix", spec)
	}
	switch kind {
	case "file":
		if err := os.MkdirAll(rest, 0o700); err != nil {
			return nil, err
		}
		return &FileOrgKEKs{Dir: rest}, nil
	case "transit":
		url, mount, _ := strings.Cut(rest, "#")
		tok, err := readToken(tokenFile)
		if err != nil {
			return nil, err
		}
		return NewTransit(url, mount, tok), nil
	case "kms":
		region, prefix, _ := strings.Cut(rest, "#")
		return NewKMS(ctx, region, prefix)
	}
	return nil, fmt.Errorf("keys: kek_store %q: unknown kind %q", spec, kind)
}

func readToken(path string) (string, error) {
	if path == "" {
		if t := os.Getenv("BAO_TOKEN"); t != "" {
			return t, nil
		}
		return os.Getenv("VAULT_TOKEN"), nil
	}
	b, err := os.ReadFile(path) // #nosec G304 -- operator configuration
	if err != nil {
		return "", fmt.Errorf("keys: token file: %w", err)
	}
	return strings.TrimSpace(string(b)), nil
}
