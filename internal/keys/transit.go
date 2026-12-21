package keys

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// Transit is OrgKEKs on OpenBao or Vault's Transit engine, over its HTTP API. Each org's key
// is an aes256-gcm96 key named gitdb-org-<id>; wrapping uses Transit's associated_data, so a
// DEK wrapped for one bundle can't be unwrapped for another. The token needs encrypt,
// decrypt, create, rotate and (for erasure) delete on the org keys.
type Transit struct {
	addr, mount, token string
	hc                 *http.Client
}

// NewTransit returns Transit at addr (e.g. https://bao:8200) on mount (default "transit").
func NewTransit(addr, mount, token string) *Transit {
	if mount == "" {
		mount = "transit"
	}
	return &Transit{addr: strings.TrimRight(addr, "/"), mount: strings.Trim(mount, "/"), token: token,
		hc: &http.Client{Timeout: 30 * time.Second}}
}

// errTransitNotFound is a 404 from Transit.
var errTransitNotFound = errors.New("keys: transit: not found")

func (t *Transit) call(ctx context.Context, method, path string, in, out any) error {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, t.addr+"/v1/"+t.mount+"/"+path, body)
	if err != nil {
		return err
	}
	req.Header.Set("X-Vault-Token", t.token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := t.hc.Do(req)
	if err != nil {
		return fmt.Errorf("keys: transit %s: %w", path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	// Transit's sign and encrypt answer a missing key with 400 "... key not found".
	if resp.StatusCode == http.StatusNotFound || (resp.StatusCode == http.StatusBadRequest && bytes.Contains(b, []byte("key not found"))) {
		return fmt.Errorf("%w: %s", errTransitNotFound, path)
	}
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("keys: transit %s: %s: %s", path, resp.Status, strings.TrimSpace(string(b)))
	}
	if out != nil && len(b) > 0 {
		return json.Unmarshal(b, out)
	}
	return nil
}

// For implements OrgKEKs.
func (t *Transit) For(ctx context.Context, org int64, create bool) (KEK, error) {
	name := OrgKEKName(org)
	err := t.call(ctx, http.MethodGet, "keys/"+name, nil, nil)
	if errors.Is(err, errTransitNotFound) {
		if !create {
			return nil, fmt.Errorf("%w: org %d", ErrNoKEK, org)
		}
		err = t.call(ctx, http.MethodPost, "keys/"+name, map[string]any{"type": "aes256-gcm96"}, nil)
	}
	if err != nil {
		return nil, err
	}
	return &transitKEK{t: t, name: name}, nil
}

// Rotate implements OrgKEKs.
func (t *Transit) Rotate(ctx context.Context, org int64) error {
	return t.call(ctx, http.MethodPost, "keys/"+OrgKEKName(org)+"/rotate", map[string]any{}, nil)
}

// Destroy implements OrgKEKs. Transit refuses to delete a key until deletion_allowed is set.
func (t *Transit) Destroy(ctx context.Context, org int64) error {
	name := OrgKEKName(org)
	err := t.call(ctx, http.MethodGet, "keys/"+name, nil, nil)
	if errors.Is(err, errTransitNotFound) {
		return nil // already gone (Transit answers config on a missing key with a 400)
	}
	if err != nil {
		return err
	}
	if err := t.call(ctx, http.MethodPost, "keys/"+name+"/config", map[string]any{"deletion_allowed": true}, nil); err != nil {
		return err
	}
	return t.call(ctx, http.MethodDelete, "keys/"+name, nil, nil)
}

type transitKEK struct {
	t    *Transit
	name string
}

func (k *transitKEK) Ref() string { return "transit:" + k.t.mount + "/" + k.name }

func (k *transitKEK) Wrap(ctx context.Context, plaintext, aad []byte) ([]byte, int, error) {
	var out struct {
		Data struct {
			Ciphertext string `json:"ciphertext"`
		} `json:"data"`
	}
	if err := k.t.call(ctx, http.MethodPost, "encrypt/"+k.name, map[string]any{
		"plaintext": base64.StdEncoding.EncodeToString(plaintext), "associated_data": base64.StdEncoding.EncodeToString(aad),
	}, &out); err != nil {
		return nil, 0, err
	}
	v, err := transitVersion(out.Data.Ciphertext)
	if err != nil {
		return nil, 0, err
	}
	return []byte(out.Data.Ciphertext), v, nil
}

func (k *transitKEK) Unwrap(ctx context.Context, wrapped, aad []byte, version int) ([]byte, error) {
	if v, err := transitVersion(string(wrapped)); err != nil || v != version {
		return nil, fmt.Errorf("keys: transit ciphertext is not v%d", version)
	}
	var out struct {
		Data struct {
			Plaintext string `json:"plaintext"`
		} `json:"data"`
	}
	err := k.t.call(ctx, http.MethodPost, "decrypt/"+k.name, map[string]any{
		"ciphertext": string(wrapped), "associated_data": base64.StdEncoding.EncodeToString(aad),
	}, &out)
	if errors.Is(err, errTransitNotFound) {
		return nil, fmt.Errorf("%w: %s destroyed", ErrUnknownVersion, k.name)
	}
	if err != nil {
		return nil, err
	}
	return base64.StdEncoding.DecodeString(out.Data.Plaintext)
}

// transitVersion reads N from "vault:vN:...".
func transitVersion(ct string) (int, error) {
	parts := strings.SplitN(ct, ":", 3)
	if len(parts) != 3 || parts[0] != "vault" || !strings.HasPrefix(parts[1], "v") {
		return 0, errors.New("keys: not a transit ciphertext")
	}
	return strconv.Atoi(parts[1][1:])
}
