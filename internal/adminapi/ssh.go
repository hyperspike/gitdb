package adminapi

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"path"
	"strings"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/hyperspike/gitdb/internal/auth"
)

// SSHKey is a registered SSH key as the API shows it.
type SSHKey struct {
	ID          int64           `json:"id"`
	PublicKey   string          `json:"public_key"`
	Fingerprint string          `json:"fingerprint"`
	Scope       json.RawMessage `json:"scope"`
	Description string          `json:"description,omitempty"`
	CreatedAt   time.Time       `json:"created_at"`
	LastUsedAt  *time.Time      `json:"last_used_at,omitempty"`
}

// SSHStore is the Store's SSH part (M3.S2).
type SSHStore interface {
	AddSSHKey(ctx context.Context, actor *auth.Principal, principal int64, lookup, publicKey []byte, scope json.RawMessage, desc string) (int64, error)
	ListSSHKeys(ctx context.Context, actor *auth.Principal, principal int64) ([]SSHKey, error)
	AddSSHCA(ctx context.Context, actor *auth.Principal, fingerprint string, key []byte, pattern string, org *int64) (int64, error)
	RevokeSSHCert(ctx context.Context, actor *auth.Principal, issuer int64, keyID *string, serial *int64) error
}

// parseKey reads an authorized_keys line; certificates aren't keys to register.
func parseKey(s string) (ssh.PublicKey, error) {
	k, _, _, _, err := ssh.ParseAuthorizedKey([]byte(strings.TrimSpace(s)))
	if err != nil {
		return nil, bad("bad public_key: want one authorized_keys line")
	}
	if _, ok := k.(*ssh.Certificate); ok {
		return nil, bad("public_key is a certificate; register its CA instead")
	}
	switch k.Type() {
	case ssh.KeyAlgoED25519, ssh.KeyAlgoSKED25519, ssh.KeyAlgoECDSA256, ssh.KeyAlgoECDSA384, ssh.KeyAlgoECDSA521,
		ssh.KeyAlgoSKECDSA256, ssh.KeyAlgoRSA:
	default:
		return nil, bad("unsupported key type %s", k.Type())
	}
	if ck, ok := k.(ssh.CryptoPublicKey); ok && k.Type() == ssh.KeyAlgoRSA {
		if rk, ok := ck.CryptoPublicKey().(interface{ Size() int }); ok && rk.Size()*8 < 2048 {
			return nil, bad("RSA keys must be at least 2048 bits")
		}
	}
	return k, nil
}

func (a *API) principalOrSelf(ctx context.Context, actor *auth.Principal, name string) (int64, error) {
	if name == "" {
		return actor.ID, nil
	}
	return a.cfg.Store.PrincipalID(ctx, actor, name)
}

func (a *API) addSSHKey(r *request) (any, error) {
	var in struct {
		Principal   string      `json:"principal"` // name; empty means the caller
		PublicKey   string      `json:"public_key"`
		Scope       *tokenScope `json:"scope"`
		Description string      `json:"description"`
	}
	if err := decode(r, &in); err != nil {
		return nil, err
	}
	k, err := a.AddSSHKey(r.ctx, r.actor, in.Principal, in.PublicKey, in.Scope, in.Description)
	if err != nil {
		return nil, err
	}
	return map[string]any{"id": k.ID, "fingerprint": k.Fingerprint}, nil
}

func (a *API) listSSHKeys(r *request) (any, error) {
	return a.ListSSHKeys(r.ctx, r.actor, r.URL.Query().Get("principal"))
}

// AddSSHKey registers publicKey (one authorized_keys line) for the principal called name, or
// for actor when name is empty. Who may: as for tokens.
func (a *API) AddSSHKey(ctx context.Context, actor *auth.Principal, name, publicKey string, scope *tokenScope, desc string) (SSHKey, error) {
	k, err := parseKey(publicKey)
	if err != nil {
		return SSHKey{}, err
	}
	principal, err := a.principalOrSelf(ctx, actor, name)
	if err != nil {
		return SSHKey{}, err
	}
	sc, err := scopeJSON(scope)
	if err != nil {
		return SSHKey{}, err
	}
	fp := sha256.Sum256(k.Marshal())
	id, err := a.cfg.Store.AddSSHKey(ctx, actor, principal, fp[:], k.Marshal(), sc, desc)
	if err != nil {
		return SSHKey{}, err
	}
	return SSHKey{ID: id, PublicKey: strings.TrimSpace(string(ssh.MarshalAuthorizedKey(k))), Fingerprint: ssh.FingerprintSHA256(k),
		Scope: sc, Description: desc, CreatedAt: time.Now().UTC()}, nil
}

// ListSSHKeys lists the live SSH keys of the principal called name, or actor's own.
func (a *API) ListSSHKeys(ctx context.Context, actor *auth.Principal, name string) ([]SSHKey, error) {
	principal, err := a.principalOrSelf(ctx, actor, name)
	if err != nil {
		return nil, err
	}
	keys, err := a.cfg.Store.ListSSHKeys(ctx, actor, principal)
	if err != nil {
		return nil, err
	}
	if keys == nil {
		keys = []SSHKey{}
	}
	return keys, nil
}

// RevokeSSHKey revokes a key, as DELETE /api/v1/ssh-keys/{id} does: a key is a credential,
// revoked as a token is.
func (a *API) RevokeSSHKey(ctx context.Context, actor *auth.Principal, id int64) error {
	return a.cfg.Store.RevokeToken(ctx, actor, id)
}

func (a *API) addIssuer(r *request) (any, error) {
	var in struct {
		Kind             string `json:"kind"`
		PublicKey        string `json:"public_key"`
		PrincipalPattern string `json:"principal_pattern"`
		Org              string `json:"org"`
		// OIDC
		Issuer        string `json:"issuer"`
		Audience      string `json:"audience"`
		Login         bool   `json:"login"`
		AutoProvision bool   `json:"auto_provision"`
		UserTokens    bool   `json:"user_tokens"`
		JWKSURL       string `json:"jwks_url"`
		CAPEM         string `json:"ca_pem"`
	}
	if err := decode(r, &in); err != nil {
		return nil, err
	}
	if in.Kind == "oidc" {
		return a.addOIDCIssuer(r, OIDCIssuerInput{Issuer: in.Issuer, Audience: in.Audience, Login: in.Login,
			AutoProvision: in.AutoProvision, UserTokens: in.UserTokens, JWKSURL: in.JWKSURL, CAPEM: in.CAPEM}, in.Org)
	}
	if in.Kind != "ssh_ca" {
		return nil, bad("kind must be ssh_ca or oidc")
	}
	id, fp, err := a.AddSSHCA(r.ctx, r.actor, in.PublicKey, in.PrincipalPattern, in.Org)
	if err != nil {
		return nil, err
	}
	return map[string]any{"id": id, "fingerprint": fp}, nil
}

// AddSSHCA trusts an SSH user-certificate authority, as POST /api/v1/issuers with kind ssh_ca
// does, and returns its issuer id and key fingerprint. org "" is site-wide.
func (a *API) AddSSHCA(ctx context.Context, actor *auth.Principal, publicKey, pattern, org string) (int64, string, error) {
	k, err := parseKey(publicKey)
	if err != nil {
		return 0, "", err
	}
	if pattern != "" {
		if _, err := path.Match(pattern, ""); err != nil {
			return 0, "", bad("bad principal_pattern %q", pattern)
		}
	}
	var orgID *int64
	if org != "" {
		o, err := a.cfg.Store.OrgByName(ctx, org)
		if err != nil {
			return 0, "", err
		}
		orgID = &o.ID
	}
	fp := ssh.FingerprintSHA256(k)
	id, err := a.cfg.Store.AddSSHCA(ctx, actor, fp, k.Marshal(), pattern, orgID)
	if err != nil {
		return 0, "", err
	}
	return id, fp, nil
}

// DisableSSHCA stops trusting the SSH CA with issuer id id; ErrNotFound if there's no such CA
// the actor may see.
func (a *API) DisableSSHCA(ctx context.Context, actor *auth.Principal, id int64) error {
	all, err := a.cfg.Store.ListIssuers(ctx, actor)
	if err != nil {
		return err
	}
	for _, i := range all {
		if i.ID == id && i.Kind == "ssh_ca" && !i.Disabled {
			return a.cfg.Store.DisableIssuer(ctx, actor, id)
		}
	}
	return ErrNotFound
}

func (a *API) revokeSSHCert(r *request) (any, error) {
	issuer, err := pathID(r, "id")
	if err != nil {
		return nil, err
	}
	var in struct {
		KeyID  *string `json:"key_id"`
		Serial *uint64 `json:"serial"`
	}
	if err := decode(r, &in); err != nil {
		return nil, err
	}
	if (in.KeyID == nil || *in.KeyID == "") && in.Serial == nil {
		return nil, bad("give key_id, serial or both")
	}
	var serial *int64
	if in.Serial != nil {
		s := int64(*in.Serial) // #nosec G115 -- stored as its bit pattern, as auth does
		serial = &s
	}
	if in.KeyID != nil && *in.KeyID == "" {
		in.KeyID = nil
	}
	return nil, a.cfg.Store.RevokeSSHCert(r.ctx, r.actor, issuer, in.KeyID, serial)
}

func scopeJSON(s *tokenScope) (json.RawMessage, error) {
	if s == nil {
		return json.RawMessage(`{}`), nil
	}
	if s.MaxRole != "" && auth.ParseRole(s.MaxRole) == auth.NoAccess {
		return nil, bad("bad scope max_role %q", s.MaxRole)
	}
	for _, p := range s.RefPatterns {
		if err := auth.CheckRefPattern(p); err != nil {
			return nil, bad("bad scope: %v", err)
		}
	}
	return json.Marshal(s)
}
