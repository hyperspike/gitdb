package auth

import (
	"context"
	"encoding/hex"
	"fmt"
	"path"
	"time"
)

// SSHCA is a trusted SSH certificate authority (trusted_issuers, kind 'ssh_ca').
type SSHCA struct {
	IssuerID int64
	// Key is the CA's public key in SSH wire format.
	Key []byte
	// PrincipalPattern is a glob certified user names must match; empty allows any.
	PrincipalPattern string
	// OrgID is the owning org, or 0 for a site-wide CA.
	OrgID int64
	// Fingerprint is the CA key's "SHA256:…" fingerprint.
	Fingerprint string
}

// Allows reports whether the CA may certify the user called name.
func (ca *SSHCA) Allows(name string) bool {
	if ca.PrincipalPattern == "" {
		return true
	}
	ok, err := path.Match(ca.PrincipalPattern, name)
	return ok && err == nil
}

// SSHKey authenticates a registered SSH key by the raw SHA-256 of its wire form (design
// §11.2). The key's scope applies, as a token's does, which is how a deploy key is limited to
// one repo.
func (a *Authenticator) SSHKey(ctx context.Context, fingerprint []byte) (*Principal, error) {
	key := "ssh_key:" + hex.EncodeToString(fingerprint)
	now := a.clock.Now()
	a.mu.Lock()
	e, hit := a.cache[key]
	a.mu.Unlock()
	if !hit || now.After(e.exp) {
		var err error
		if e, err = a.lookup(ctx, fingerprint, "ssh_key", now); err != nil {
			return nil, err
		}
		a.store1(key, e, now)
	}
	return a.use(ctx, e, now)
}

// SSHCA returns the trusted CA whose key has this fingerprint ("SHA256:…"), or nil. Lookups,
// misses included, are cached for the TTL.
func (a *Authenticator) SSHCA(ctx context.Context, fingerprint string) (*SSHCA, error) {
	now := a.clock.Now()
	a.mu.Lock()
	e, hit := a.cas[fingerprint]
	a.mu.Unlock()
	if !hit || now.After(e.exp) {
		ca, ok, err := a.store.LookupSSHCA(ctx, fingerprint)
		if err != nil {
			return nil, err
		}
		e = caEntry{exp: now.Add(a.ttl)}
		if ok {
			ca.Fingerprint = fingerprint
			e.ca = &ca
		}
		a.mu.Lock()
		if len(a.cas) >= 1000 {
			clear(a.cas)
		}
		a.cas[fingerprint] = e
		a.mu.Unlock()
	}
	return e.ca, nil
}

type caEntry struct {
	ca  *SSHCA
	exp time.Time
}

// SSHCertUser resolves the user a certificate from ca names. The caller has already checked
// the certificate itself: its signature, validity window, type and options. It fails with
// ErrUnauthenticated when the CA may not certify that name, the user doesn't exist or is
// disabled, or the certificate's key ID or serial is revoked. The principal carries no
// credential, so no scope applies; a CA owned by an org confines it to that org. Its Subject
// is "ssh_ca:" and the CA's fingerprint, so an AuthzProvider can tell which CA vouched for it.
func (a *Authenticator) SSHCertUser(ctx context.Context, ca *SSHCA, name, keyID string, serial uint64) (*Principal, error) {
	if !ca.Allows(name) {
		return nil, ErrUnauthenticated
	}
	key := fmt.Sprintf("ssh_cert:%d:%d:%q:%q", ca.IssuerID, serial, keyID, name)
	now := a.clock.Now()
	a.mu.Lock()
	e, hit := a.cache[key]
	a.mu.Unlock()
	if !hit || now.After(e.exp) {
		// The serial is a uint64 on the wire and a bigint in PG: stored as its two's complement.
		id, revoked, ok, err := a.store.LookupCertUser(ctx, ca.IssuerID, name, keyID, int64(serial)) // #nosec G115 -- bit pattern kept on purpose
		if err != nil {
			return nil, err
		}
		e = authEntry{exp: now.Add(a.ttl)}
		if ok && !revoked {
			e.p = &Principal{ID: id, Kind: "user", Method: "ssh_cert", OrgLimit: ca.OrgID, Subject: "ssh_ca:" + ca.Fingerprint}
		}
		a.store1(key, e, now)
	}
	return a.use(ctx, e, now)
}
