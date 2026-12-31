// Package certs holds the TLS material services load from files: service identities in
// certificates, key pairs and CA bundles that reload when the files change, and checks that
// secret files aren't readable by everyone (M4.X1).
//
// A service's identity is a URI SAN of the form spiffe://<trust domain>/<role>/<name>, for
// example spiffe://gitdb/node/node1 (design §10.2). cert-manager, OpenBao/Vault PKI and step-ca
// all issue URI SANs, so issuance needs no GitDB-specific tooling.
package certs

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"
)

// Role is what a service is allowed to be in the cluster.
type Role string

// The roles that hold mTLS certificates.
const (
	RoleNode       Role = "node"
	RoleRouter     Role = "router"
	RoleReconciler Role = "reconciler"
	// RoleAdmin is gitdb-admin, for the RPCs an operator's tools make (check --full).
	RoleAdmin Role = "admin"
)

// DefaultTrustDomain is the trust domain when tls.trust_domain isn't set.
const DefaultTrustDomain = "gitdb"

// Identity is a service's role and name, e.g. node "node1" or router "router1".
type Identity struct {
	Role Role
	Name string
}

func (i Identity) String() string { return string(i.Role) + "/" + i.Name }

// URI is the identity's URI SAN in trustDomain.
func (i Identity) URI(trustDomain string) *url.URL {
	return &url.URL{Scheme: "spiffe", Host: trustDomain, Path: "/" + string(i.Role) + "/" + i.Name}
}

// ErrNoIdentity means a certificate has no GitDB identity in the trust domain.
var ErrNoIdentity = errors.New("certificate has no gitdb identity")

// IdentityOf returns the identity in cert's URI SANs. A certificate must carry exactly one
// spiffe URI in trustDomain, naming a known role and a name.
func IdentityOf(cert *x509.Certificate, trustDomain string) (Identity, error) {
	var found []Identity
	for _, u := range cert.URIs {
		if u.Scheme != "spiffe" || u.Host != trustDomain {
			continue
		}
		role, name, ok := strings.Cut(strings.TrimPrefix(u.Path, "/"), "/")
		if !ok || name == "" || strings.Contains(name, "/") || u.RawQuery != "" || u.Fragment != "" {
			return Identity{}, fmt.Errorf("%w: malformed %s", ErrNoIdentity, u)
		}
		switch r := Role(role); r {
		case RoleNode, RoleRouter, RoleReconciler, RoleAdmin:
			found = append(found, Identity{Role: r, Name: name})
		default:
			return Identity{}, fmt.Errorf("%w: unknown role in %s", ErrNoIdentity, u)
		}
	}
	switch len(found) {
	case 0:
		return Identity{}, fmt.Errorf("%w: no spiffe://%s/ URI SAN", ErrNoIdentity, trustDomain)
	case 1:
		return found[0], nil
	}
	return Identity{}, fmt.Errorf("%w: %d identities in one certificate", ErrNoIdentity, len(found))
}

// VerifyPeer checks a peer's certificate chain against roots for usage (client or server
// auth) and returns its identity. Callers use it from tls.Config.VerifyConnection, so the
// roots can change without rebuilding the tls.Config.
func VerifyPeer(cs tls.ConnectionState, roots *x509.CertPool, usage x509.ExtKeyUsage, trustDomain string) (Identity, error) {
	if len(cs.PeerCertificates) == 0 {
		return Identity{}, errors.New("tls: peer sent no certificate")
	}
	inter := x509.NewCertPool()
	for _, c := range cs.PeerCertificates[1:] {
		inter.AddCert(c)
	}
	leaf := cs.PeerCertificates[0]
	if _, err := leaf.Verify(x509.VerifyOptions{Roots: roots, Intermediates: inter, KeyUsages: []x509.ExtKeyUsage{usage}}); err != nil {
		return Identity{}, fmt.Errorf("tls: verify peer: %w", err)
	}
	return IdentityOf(leaf, trustDomain)
}

// Files names a service's TLS files. CAFile may be empty for a server that doesn't verify
// clients (the router's HTTPS certificate).
type Files struct {
	CAFile, CertFile, KeyFile string
}

// stamp is what a file looked like at the last load; a change in any of them means reload.
// Kubernetes swaps a Secret's files with a symlink rename, which os.Stat follows.
type stamp struct {
	mod  time.Time
	size int64
	// file tells files apart that share a size and a modification time, as
	// a rename of a new file over the old one within the filesystem's
	// timestamp granularity does (fileID: the inode on Unix).
	file uint64
}

// Source holds a key pair and CA bundle loaded from Files and reloads them when the files
// change, so certificates rotate without a restart (M4.X1). Each new TLS handshake asks for
// the current material, and Source checks the files at most once per CheckEvery. If a reload
// fails (a half-written pair, a bad PEM) the previous material stays in use and OnError hears
// about it. Connections already open keep the certificate they started with.
type Source struct {
	files      Files
	checkEvery time.Duration
	onError    func(error)
	onReload   func()
	now        func() time.Time

	mu      sync.Mutex
	cert    *tls.Certificate
	pool    *x509.CertPool
	stamps  [3]stamp
	checked time.Time
}

// Options tune a Source.
type Options struct {
	// CheckEvery is how often the files are statted, at most; zero means 5s.
	CheckEvery time.Duration
	// OnError hears about reloads that failed; the old material stays in use.
	OnError func(error)
	// OnReload is called after material was reloaded (not on the first load).
	OnReload func()
	// Now is the clock; nil uses time.Now.
	Now func() time.Time
	// Watch, when set, also checks the files every CheckEvery until it is done, not only when
	// a handshake asks. Long-lived connections make few handshakes, and without it a renewal,
	// or a renewal that failed to load, would go unnoticed until the next one.
	Watch context.Context
}

// Load reads f once and returns a Source that keeps it current. The first load must succeed.
// A Source of only a CA bundle (no CertFile or KeyFile) verifies peers without presenting a
// certificate.
func Load(f Files, o Options) (*Source, error) {
	if (f.CertFile == "") != (f.KeyFile == "") {
		return nil, errors.New("tls: cert_file and key_file must be set together")
	}
	if f.CertFile == "" && f.CAFile == "" {
		return nil, errors.New("tls: no files configured")
	}
	s := &Source{files: f, checkEvery: o.CheckEvery, onError: o.OnError, onReload: o.OnReload, now: o.Now}
	if s.checkEvery <= 0 {
		s.checkEvery = 5 * time.Second
	}
	if s.onError == nil {
		s.onError = func(error) {}
	}
	if s.now == nil {
		s.now = time.Now
	}
	st, err := s.stat()
	if err != nil {
		return nil, err
	}
	if err := s.load(st); err != nil {
		return nil, err
	}
	s.checked = s.now()
	if o.Watch != nil {
		go s.watch(o.Watch)
	}
	return s, nil
}

func (s *Source) watch(ctx context.Context) {
	t := time.NewTicker(s.checkEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			s.mu.Lock()
			s.refresh()
			s.mu.Unlock()
		}
	}
}

func (s *Source) paths() [3]string {
	return [3]string{s.files.CAFile, s.files.CertFile, s.files.KeyFile}
}

func (s *Source) stat() ([3]stamp, error) {
	var out [3]stamp
	for i, p := range s.paths() {
		if p == "" {
			continue
		}
		fi, err := os.Stat(p)
		if err != nil {
			return out, fmt.Errorf("tls: %w", err)
		}
		out[i] = stamp{mod: fi.ModTime(), size: fi.Size(), file: fileID(fi)}
	}
	return out, nil
}

// load reads the files; the caller holds mu or owns s.
func (s *Source) load(st [3]stamp) error {
	var pool *x509.CertPool
	if s.files.CAFile != "" {
		ca, err := os.ReadFile(s.files.CAFile)
		if err != nil {
			return fmt.Errorf("tls: %w", err)
		}
		pool = x509.NewCertPool()
		if !pool.AppendCertsFromPEM(ca) {
			return fmt.Errorf("tls: no certificates in %s", s.files.CAFile)
		}
	}
	var cert *tls.Certificate
	if s.files.CertFile != "" {
		c, err := tls.LoadX509KeyPair(s.files.CertFile, s.files.KeyFile)
		if err != nil {
			return fmt.Errorf("tls: %w", err)
		}
		cert = &c
	}
	s.cert, s.pool, s.stamps = cert, pool, st
	return nil
}

// refresh reloads the files if they changed since the last load.
func (s *Source) refresh() {
	now := s.now()
	if now.Sub(s.checked) < s.checkEvery {
		return
	}
	s.checked = now
	st, err := s.stat()
	if err != nil {
		s.onError(err)
		return
	}
	if st == s.stamps {
		return
	}
	if err := s.load(st); err != nil {
		// Remember what failed, so the error is reported once per change rather than on
		// every handshake; the next write to any file retries.
		s.stamps = st
		s.onError(err)
		return
	}
	if s.onReload != nil {
		s.onReload()
	}
}

// Reload checks the files now, whatever CheckEvery says.
func (s *Source) Reload() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.checked = time.Time{}
	s.refresh()
}

// Certificate returns the current key pair (nil when no CertFile).
func (s *Source) Certificate() *tls.Certificate {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.refresh()
	return s.cert
}

// Pool returns the current CA bundle (nil when no CAFile).
func (s *Source) Pool() *x509.CertPool {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.refresh()
	return s.pool
}
