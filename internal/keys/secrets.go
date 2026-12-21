package keys

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// Secrets resolves the credential references a forge passes for mirrors (M6.X1): the forge
// keeps the secret in OpenBao and gitdb reads it when it dials, so the secret never crosses
// the API. A reference is "<path>#<field>"; for OpenBao, path starts with the KV v2 mount.
type Secrets interface {
	Read(ctx context.Context, ref string) (string, error)
}

// ErrNoSecret is a reference that names nothing.
var ErrNoSecret = errors.New("keys: no such secret")

var (
	secretPath  = regexp.MustCompile(`^[A-Za-z0-9_.-]+(/[A-Za-z0-9_.-]+)*$`)
	secretField = regexp.MustCompile(`^[A-Za-z0-9_.-]+$`)
)

// SplitSecretRef checks a reference and splits it into path and field.
func SplitSecretRef(ref string) (path, field string, err error) {
	path, field, ok := strings.Cut(ref, "#")
	if !ok || !secretPath.MatchString(path) || !secretField.MatchString(field) {
		return "", "", fmt.Errorf("keys: credential reference %q is not <path>#<field>", ref)
	}
	for p := range strings.SplitSeq(path, "/") {
		if p == "." || p == ".." {
			return "", "", fmt.Errorf("keys: credential reference %q climbs", ref)
		}
	}
	return path, field, nil
}

// ParseSecrets parses a mirror_secrets setting:
//
//	file:<dir>   JSON objects in files under dir: <path>#<field> is field of dir/<path>
//	bao:<url>    OpenBao/Vault KV v2 at url: <mount>/<path>#<field>; the token (read on the
//	             mirrors' paths) is read from tokenFile
func ParseSecrets(spec, tokenFile string) (Secrets, error) {
	kind, rest, ok := strings.Cut(spec, ":")
	if !ok || rest == "" {
		return nil, fmt.Errorf("keys: mirror_secrets %q: want a file or bao prefix", spec)
	}
	switch kind {
	case "file":
		return FileSecrets{Dir: rest}, nil
	case "bao":
		tok, err := readToken(tokenFile)
		if err != nil {
			return nil, err
		}
		return KVSecrets{addr: strings.TrimRight(rest, "/"), token: tok}, nil
	}
	return nil, fmt.Errorf("keys: mirror_secrets %q: unknown kind %q", spec, kind)
}

// FileSecrets reads JSON files under Dir (compose and tests).
type FileSecrets struct{ Dir string }

// Read implements Secrets.
func (f FileSecrets) Read(_ context.Context, ref string) (string, error) {
	path, field, err := SplitSecretRef(ref)
	if err != nil {
		return "", err
	}
	b, err := os.ReadFile(filepath.Join(f.Dir, filepath.FromSlash(path))) // #nosec G304 -- checked: no climbing, under Dir
	if errors.Is(err, os.ErrNotExist) {
		return "", fmt.Errorf("%w: %s", ErrNoSecret, ref)
	}
	if err != nil {
		return "", err
	}
	var m map[string]string
	if err := json.Unmarshal(b, &m); err != nil {
		return "", fmt.Errorf("keys: secret %s: %w", path, err)
	}
	v, ok := m[field]
	if !ok {
		return "", fmt.Errorf("%w: %s", ErrNoSecret, ref)
	}
	return v, nil
}

// KVSecrets reads OpenBao/Vault KV v2.
type KVSecrets struct{ addr, token string }

// NewKVSecrets returns KVSecrets at addr with token.
func NewKVSecrets(addr, token string) KVSecrets {
	return KVSecrets{addr: strings.TrimRight(addr, "/"), token: token}
}

// Read implements Secrets.
func (k KVSecrets) Read(ctx context.Context, ref string) (string, error) {
	path, field, err := SplitSecretRef(ref)
	if err != nil {
		return "", err
	}
	mount, rest, ok := strings.Cut(path, "/")
	if !ok {
		return "", fmt.Errorf("keys: credential reference %q has no path under its mount", ref)
	}
	var out struct {
		Data struct {
			Data map[string]any `json:"data"`
		} `json:"data"`
	}
	t := NewTransit(k.addr, mount, k.token)
	if err := t.call(ctx, http.MethodGet, "data/"+rest, nil, &out); err != nil {
		if errors.Is(err, errTransitNotFound) {
			return "", fmt.Errorf("%w: %s", ErrNoSecret, ref)
		}
		return "", fmt.Errorf("keys: reading %s: %w", path, err)
	}
	v, ok := out.Data.Data[field].(string)
	if !ok {
		return "", fmt.Errorf("%w: %s", ErrNoSecret, ref)
	}
	return v, nil
}
