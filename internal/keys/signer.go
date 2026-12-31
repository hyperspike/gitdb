package keys

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Signer signs what the server writes (M6.G1): the commits and tags of API writes, with the
// org's ed25519 key, or the instance key when the org has none. With Transit no private key
// is ever on a node.
type Signer interface {
	// Sign signs msg (raw ed25519, no prehash) with org's key or, when org has none, the
	// instance key, and names the key version that signed.
	Sign(ctx context.Context, org int64, msg []byte) (sig []byte, key SigningKey, err error)
	// Keys lists every version of org's key (0: the instance key's), oldest first; none for
	// an org without a key of its own.
	Keys(ctx context.Context, org int64) ([]SigningKey, error)
	// Orgs lists the orgs with a key of their own.
	Orgs(ctx context.Context) ([]int64, error)
}

// VersionSigner signs with one given version of a key, for certifying it (OpenPGP
// self-signatures); Signer.Sign always uses the newest.
type VersionSigner interface {
	SignVersion(ctx context.Context, k SigningKey, msg []byte) ([]byte, error)
}

// KeyAdmin rotates signing keys (M6.G1): RotateKey adds a version to org's key, creating the
// key when org has none (org 0: the instance key), and returns the new version. Signers pick
// it up within a minute.
type KeyAdmin interface {
	RotateKey(ctx context.Context, org int64) (SigningKey, error)
}

// SigningKey is one version of a signing key.
type SigningKey struct {
	// Name is the key's name: gitdb-signing, or gitdb-signing-org-<id>.
	Name    string
	Org     int64
	Version int
	Public  ed25519.PublicKey
	Created time.Time
}

// SigningKeyName names org's signing key; org 0 is the instance key.
func SigningKeyName(org int64) string {
	if org == 0 {
		return "gitdb-signing"
	}
	return orgKeyPrefix + strconv.FormatInt(org, 10)
}

// ErrNoCommitKey is a commit-signing key that doesn't exist.
var ErrNoCommitKey = errors.New("keys: no such signing key")

// ParseSigner parses a signing_keys setting:
//
//	file:<dir>                key files in dir (compose, tests, gitdbtest); every process
//	                          that signs must share dir
//	transit:<url>[#<mount>]   OpenBao/Vault Transit, mount "transit" by default; the token
//	                          (sign, and read on the keys) is read from tokenFile
func ParseSigner(spec, tokenFile string) (Signer, error) {
	kind, rest, ok := strings.Cut(spec, ":")
	if !ok || rest == "" {
		return nil, fmt.Errorf("keys: signing_keys %q: want a file or transit prefix", spec)
	}
	switch kind {
	case "file":
		if err := os.MkdirAll(rest, 0o700); err != nil {
			return nil, err
		}
		return &FileSigner{Dir: rest}, nil
	case "transit":
		url, mount, _ := strings.Cut(rest, "#")
		tok, err := readToken(tokenFile)
		if err != nil {
			return nil, err
		}
		return NewTransitSigner(NewTransit(url, mount, tok)), nil
	}
	return nil, fmt.Errorf("keys: signing_keys %q: unknown kind %q", spec, kind)
}

// FileSigner keeps ed25519 seeds in Dir, one file per key version: <name>.<version>.key.
// The instance key is made on first use; org keys only by RotateFileSigningKey.
type FileSigner struct {
	Dir string
	mu  sync.Mutex
}

func (f *FileSigner) versions(name string) ([]int, error) {
	m, err := filepath.Glob(filepath.Join(f.Dir, name+".*.key"))
	if err != nil {
		return nil, err
	}
	var vs []int
	for _, p := range m {
		v, err := strconv.Atoi(strings.TrimSuffix(strings.TrimPrefix(filepath.Base(p), name+"."), ".key"))
		if err == nil && v > 0 {
			vs = append(vs, v)
		}
	}
	sort.Ints(vs)
	return vs, nil
}

func (f *FileSigner) load(name string, org int64, v int) (ed25519.PrivateKey, SigningKey, error) {
	p := filepath.Join(f.Dir, name+"."+strconv.Itoa(v)+".key")
	seed, err := os.ReadFile(p) // #nosec G304 -- under the configured key dir
	if err != nil {
		return nil, SigningKey{}, err
	}
	if len(seed) != ed25519.SeedSize {
		return nil, SigningKey{}, fmt.Errorf("keys: %s is not an ed25519 seed", p)
	}
	created, err := f.created(p)
	if err != nil {
		return nil, SigningKey{}, err
	}
	k := ed25519.NewKeyFromSeed(seed)
	return k, SigningKey{Name: name, Org: org, Version: v, Public: k.Public().(ed25519.PublicKey), Created: created}, nil
}

// created is when the key in the file p was made, which is part of its OpenPGP
// fingerprint: the Unix seconds in p's .created file (<name>.<version>.created)
// if there is one, else p's modification time. A copy of the dir, such as a
// Kubernetes Secret's volume, whose files are as new as the pod, keeps the same
// fingerprint only with the .created file.
func (f *FileSigner) created(p string) (time.Time, error) {
	cp := strings.TrimSuffix(p, ".key") + ".created"
	raw, err := os.ReadFile(cp) // #nosec G304 -- under the configured key dir
	if err == nil {
		sec, err := strconv.ParseInt(strings.TrimSpace(string(raw)), 10, 64)
		if err != nil || sec <= 0 {
			return time.Time{}, fmt.Errorf("keys: %s is not a Unix time in seconds", cp)
		}
		return time.Unix(sec, 0), nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return time.Time{}, err
	}
	info, err := os.Stat(p)
	if err != nil {
		return time.Time{}, err
	}
	return info.ModTime(), nil
}

// RotateFileSigningKey adds a version to org's key in dir (creating it), as rotating a
// Transit key does.
func RotateFileSigningKey(dir string, org int64) error {
	f := &FileSigner{Dir: dir}
	_, err := f.add(SigningKeyName(org))
	return err
}

func (f *FileSigner) add(name string) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for {
		vs, err := f.versions(name)
		if err != nil {
			return 0, err
		}
		v := 1
		if len(vs) > 0 {
			v = vs[len(vs)-1] + 1
		}
		seed := make([]byte, ed25519.SeedSize)
		if _, err := rand.Read(seed); err != nil {
			return 0, err
		}
		// O_EXCL: another process sharing the dir may be adding the same version.
		fh, err := os.OpenFile(filepath.Join(f.Dir, name+"."+strconv.Itoa(v)+".key"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600) // #nosec G304 -- under the configured key dir
		if errors.Is(err, os.ErrExist) {
			continue
		}
		if err != nil {
			return 0, err
		}
		if _, err := fh.Write(seed); err != nil {
			_ = fh.Close()
			return 0, err
		}
		if err := fh.Close(); err != nil {
			return 0, err
		}
		// The key's creation time, which a copy of the dir keeps (see created).
		created := filepath.Join(f.Dir, name+"."+strconv.Itoa(v)+".created")
		stamp := strconv.FormatInt(time.Now().Unix(), 10) + "\n"
		if err := os.WriteFile(created, []byte(stamp), 0o600); err != nil {
			return 0, err
		}
		return v, nil
	}
}

// Sign implements Signer.
func (f *FileSigner) Sign(_ context.Context, org int64, msg []byte) ([]byte, SigningKey, error) {
	for _, o := range []int64{org, 0} {
		name := SigningKeyName(o)
		vs, err := f.versions(name)
		if err != nil {
			return nil, SigningKey{}, err
		}
		if len(vs) == 0 && o == 0 {
			v, err := f.add(name)
			if err != nil {
				return nil, SigningKey{}, err
			}
			vs = []int{v}
		}
		if len(vs) == 0 {
			continue
		}
		priv, key, err := f.load(name, o, vs[len(vs)-1])
		if err != nil {
			return nil, SigningKey{}, err
		}
		return ed25519.Sign(priv, msg), key, nil
	}
	return nil, SigningKey{}, ErrNoCommitKey
}

// Keys implements Signer.
func (f *FileSigner) Keys(_ context.Context, org int64) ([]SigningKey, error) {
	name := SigningKeyName(org)
	vs, err := f.versions(name)
	if err != nil {
		return nil, err
	}
	var out []SigningKey
	for _, v := range vs {
		_, k, err := f.load(name, org, v)
		if err != nil {
			return nil, err
		}
		out = append(out, k)
	}
	return out, nil
}

// TransitSigner is Signer on Transit ed25519 keys. Whether an org has a key of its own is
// cached for a minute, so an org without one costs one 404 a minute; public keys are cached
// for good (a version's key never changes).
type TransitSigner struct {
	t *Transit
	// now is the clock; tests may replace it.
	now     func() time.Time
	mu      sync.Mutex
	missing map[int64]time.Time // org → when its key was found missing
	pubs    map[string]SigningKey
}

// NewTransitSigner returns a TransitSigner on t.
func NewTransitSigner(t *Transit) *TransitSigner {
	return &TransitSigner{t: t, now: time.Now, missing: map[int64]time.Time{}, pubs: map[string]SigningKey{}}
}

// Sign implements Signer.
func (s *TransitSigner) Sign(ctx context.Context, org int64, msg []byte) ([]byte, SigningKey, error) {
	if org != 0 {
		s.mu.Lock()
		at, gone := s.missing[org]
		s.mu.Unlock()
		if !gone || s.now().Sub(at) > time.Minute {
			sig, key, err := s.sign(ctx, org, msg)
			if !errors.Is(err, errTransitNotFound) {
				return sig, key, err
			}
			s.mu.Lock()
			s.missing[org] = s.now()
			s.mu.Unlock()
		}
	}
	sig, key, err := s.sign(ctx, 0, msg)
	if errors.Is(err, errTransitNotFound) {
		// The instance key is made on first use, if the token may.
		if err := s.t.call(ctx, http.MethodPost, "keys/"+SigningKeyName(0), map[string]any{"type": "ed25519"}, nil); err != nil {
			return nil, SigningKey{}, fmt.Errorf("keys: creating the instance signing key: %w", err)
		}
		sig, key, err = s.sign(ctx, 0, msg)
	}
	return sig, key, err
}

func (s *TransitSigner) sign(ctx context.Context, org int64, msg []byte) ([]byte, SigningKey, error) {
	name := SigningKeyName(org)
	var out struct {
		Data struct {
			Signature  string `json:"signature"`
			KeyVersion int    `json:"key_version"`
		} `json:"data"`
	}
	if err := s.t.call(ctx, http.MethodPost, "sign/"+name, map[string]any{"input": base64.StdEncoding.EncodeToString(msg)}, &out); err != nil {
		return nil, SigningKey{}, err
	}
	// "vault:v<version>:<base64>"
	parts := strings.SplitN(out.Data.Signature, ":", 3)
	if len(parts) != 3 || !strings.HasPrefix(parts[1], "v") {
		return nil, SigningKey{}, fmt.Errorf("keys: transit sign %s: unexpected signature %q", name, out.Data.Signature)
	}
	v, err := strconv.Atoi(parts[1][1:])
	if err != nil {
		return nil, SigningKey{}, fmt.Errorf("keys: transit sign %s: bad version in %q", name, out.Data.Signature)
	}
	sig, err := base64.StdEncoding.DecodeString(parts[2])
	if err != nil {
		return nil, SigningKey{}, fmt.Errorf("keys: transit sign %s: %w", name, err)
	}
	key, err := s.key(ctx, org, v)
	if err != nil {
		return nil, SigningKey{}, err
	}
	// Checked here, so a signature can never name the wrong public key.
	if !ed25519.Verify(key.Public, msg, sig) {
		return nil, SigningKey{}, fmt.Errorf("keys: transit sign %s: the signature doesn't verify with version %d", name, v)
	}
	return sig, key, nil
}

// key returns org's key at version v, from the cache or Transit.
func (s *TransitSigner) key(ctx context.Context, org int64, v int) (SigningKey, error) {
	id := SigningKeyName(org) + "/" + strconv.Itoa(v)
	s.mu.Lock()
	k, ok := s.pubs[id]
	s.mu.Unlock()
	if ok {
		return k, nil
	}
	ks, err := s.Keys(ctx, org)
	if err != nil {
		return SigningKey{}, err
	}
	for _, k := range ks {
		if k.Version == v {
			return k, nil
		}
	}
	return SigningKey{}, fmt.Errorf("%w: %s", ErrNoCommitKey, id)
}

// Keys implements Signer.
func (s *TransitSigner) Keys(ctx context.Context, org int64) ([]SigningKey, error) {
	name := SigningKeyName(org)
	var out struct {
		Data struct {
			Type string `json:"type"`
			Keys map[string]struct {
				PublicKey    string    `json:"public_key"`
				CreationTime time.Time `json:"creation_time"`
			} `json:"keys"`
		} `json:"data"`
	}
	err := s.t.call(ctx, http.MethodGet, "keys/"+name, nil, &out)
	if errors.Is(err, errTransitNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if out.Data.Type != "ed25519" {
		return nil, fmt.Errorf("keys: transit key %s is %s, not ed25519", name, out.Data.Type)
	}
	var ks []SigningKey
	for vs, e := range out.Data.Keys {
		v, err := strconv.Atoi(vs)
		if err != nil {
			continue
		}
		pub, err := base64.StdEncoding.DecodeString(e.PublicKey)
		if err != nil || len(pub) != ed25519.PublicKeySize {
			return nil, fmt.Errorf("keys: transit key %s v%d: bad public key", name, v)
		}
		ks = append(ks, SigningKey{Name: name, Org: org, Version: v, Public: pub, Created: e.CreationTime})
	}
	sort.Slice(ks, func(i, j int) bool { return ks[i].Version < ks[j].Version })
	s.mu.Lock()
	for _, k := range ks {
		s.pubs[name+"/"+strconv.Itoa(k.Version)] = k
	}
	s.mu.Unlock()
	return ks, nil
}

const orgKeyPrefix = "gitdb-signing-org-"

// Orgs implements Signer.
func (f *FileSigner) Orgs(context.Context) ([]int64, error) {
	m, err := filepath.Glob(filepath.Join(f.Dir, orgKeyPrefix+"*.key"))
	if err != nil {
		return nil, err
	}
	seen := map[int64]bool{}
	var out []int64
	for _, p := range m {
		id, _, _ := strings.Cut(strings.TrimPrefix(filepath.Base(p), orgKeyPrefix), ".")
		if n, err := strconv.ParseInt(id, 10, 64); err == nil && !seen[n] {
			seen[n] = true
			out = append(out, n)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out, nil
}

// Orgs implements Signer, with Transit's LIST on the keys (the token needs list).
func (s *TransitSigner) Orgs(ctx context.Context) ([]int64, error) {
	var out struct {
		Data struct {
			Keys []string `json:"keys"`
		} `json:"data"`
	}
	err := s.t.call(ctx, "LIST", "keys", nil, &out)
	if errors.Is(err, errTransitNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var ids []int64
	for _, k := range out.Data.Keys {
		if n, err := strconv.ParseInt(strings.TrimPrefix(k, orgKeyPrefix), 10, 64); err == nil && strings.HasPrefix(k, orgKeyPrefix) {
			ids = append(ids, n)
		}
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	return ids, nil
}

// RotateKey implements KeyAdmin.
func (f *FileSigner) RotateKey(_ context.Context, org int64) (SigningKey, error) {
	name := SigningKeyName(org)
	v, err := f.add(name)
	if err != nil {
		return SigningKey{}, err
	}
	_, k, err := f.load(name, org, v)
	return k, err
}

// RotateKey implements KeyAdmin: Transit's rotate, or a new ed25519 key.
func (s *TransitSigner) RotateKey(ctx context.Context, org int64) (SigningKey, error) {
	name := SigningKeyName(org)
	ks, err := s.Keys(ctx, org)
	if err != nil {
		return SigningKey{}, err
	}
	if len(ks) == 0 {
		err = s.t.call(ctx, http.MethodPost, "keys/"+name, map[string]any{"type": "ed25519"}, nil)
	} else {
		err = s.t.call(ctx, http.MethodPost, "keys/"+name+"/rotate", map[string]any{}, nil)
	}
	if err != nil {
		return SigningKey{}, fmt.Errorf("keys: rotating %s: %w", name, err)
	}
	s.mu.Lock()
	delete(s.missing, org)
	s.mu.Unlock()
	if ks, err = s.Keys(ctx, org); err != nil {
		return SigningKey{}, err
	}
	if len(ks) == 0 {
		return SigningKey{}, fmt.Errorf("%w: %s after rotating it", ErrNoCommitKey, name)
	}
	return ks[len(ks)-1], nil
}

// SignVersion implements VersionSigner.
func (f *FileSigner) SignVersion(_ context.Context, k SigningKey, msg []byte) ([]byte, error) {
	priv, _, err := f.load(k.Name, k.Org, k.Version)
	if err != nil {
		return nil, err
	}
	return ed25519.Sign(priv, msg), nil
}

// SignVersion implements VersionSigner: Transit's sign with key_version.
func (s *TransitSigner) SignVersion(ctx context.Context, k SigningKey, msg []byte) ([]byte, error) {
	var out struct {
		Data struct {
			Signature string `json:"signature"`
		} `json:"data"`
	}
	if err := s.t.call(ctx, http.MethodPost, "sign/"+k.Name, map[string]any{"input": base64.StdEncoding.EncodeToString(msg), "key_version": k.Version}, &out); err != nil {
		return nil, err
	}
	parts := strings.SplitN(out.Data.Signature, ":", 3)
	if len(parts) != 3 || parts[1] != "v"+strconv.Itoa(k.Version) {
		return nil, fmt.Errorf("keys: transit sign %s v%d: unexpected signature %q", k.Name, k.Version, out.Data.Signature)
	}
	sig, err := base64.StdEncoding.DecodeString(parts[2])
	if err != nil {
		return nil, err
	}
	if !ed25519.Verify(k.Public, msg, sig) {
		return nil, fmt.Errorf("keys: transit sign %s v%d: the signature doesn't verify", k.Name, k.Version)
	}
	return sig, nil
}
