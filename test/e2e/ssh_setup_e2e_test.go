//go:build e2e

package e2e

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"golang.org/x/crypto/ssh"
)

// sshEnv is the client side of git over SSH (M3.T1): one ssh_config whose Host aliases carry
// each identity, so an ssh:// URL names who connects the way a token in an https:// URL does.
// The git CLI and JGit read the config; the libgit2 helper gets the same aliases as JSON.
type sshEnv struct {
	Addr       string // router SSH, host:port
	Dir        string
	Config     string // ssh_config path
	KnownHosts string
	mu         sync.Mutex
	aliases    map[string]sshAlias
}

type sshAlias struct {
	Host       string `json:"host"`
	Port       string `json:"port"`
	Key        string `json:"key"`
	Cert       string `json:"cert,omitempty"`
	KnownHosts string `json:"known_hosts"`
}

func newSSHEnv(t *testing.T, addr string, hostKeyFiles []string) *sshEnv {
	t.Helper()
	dir := t.TempDir()
	s := &sshEnv{Addr: addr, Dir: dir, Config: filepath.Join(dir, "config"), KnownHosts: filepath.Join(dir, "known_hosts"),
		aliases: map[string]sshAlias{}}
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		t.Fatal(err)
	}
	var kh strings.Builder
	for _, f := range hostKeyFiles {
		b, err := os.ReadFile(f) // #nosec G304 -- test fixture
		if err != nil {
			t.Fatalf("SSH host key: %v (run make dev, or set GITDB_E2E_SSH_HOSTKEYS)", err)
		}
		fields := strings.Fields(string(b))
		fmt.Fprintf(&kh, "[%s]:%s %s %s\n", host, port, fields[0], fields[1])
	}
	if err := os.WriteFile(s.KnownHosts, []byte(kh.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(s.Config, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	return s
}

// newKey writes a fresh ed25519 key in OpenSSH format and returns its file and public key.
func (s *sshEnv) newKey(t *testing.T, name string) (string, ssh.Signer) {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	block, err := ssh.MarshalPrivateKey(priv, name)
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(s.Dir, name)
	if err := os.WriteFile(file, pem.EncodeToMemory(block), 0o600); err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file+".pub", ssh.MarshalAuthorizedKey(signer.PublicKey()), 0o600); err != nil {
		t.Fatal(err)
	}
	return file, signer
}

// alias adds a Host alias that connects to the router with key (and cert, if not empty).
func (s *sshEnv) alias(t *testing.T, name, key, cert string) {
	t.Helper()
	host, port, _ := net.SplitHostPort(s.Addr)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.aliases[name] = sshAlias{Host: host, Port: port, Key: key, Cert: cert, KnownHosts: s.KnownHosts}
	f, err := os.OpenFile(s.Config, os.O_APPEND|os.O_WRONLY, 0o600) // #nosec G304 -- test file
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	fmt.Fprintf(f, "Host %s\n  HostName %s\n  Port %s\n  User git\n  IdentityFile %s\n  IdentitiesOnly yes\n"+
		"  UserKnownHostsFile %s\n  StrictHostKeyChecking yes\n  BatchMode yes\n", name, host, port, key, s.KnownHosts)
	if cert != "" {
		fmt.Fprintf(f, "  CertificateFile %s\n", cert)
	}
}

// url is the ssh:// URL of path through alias.
func (s *sshEnv) url(alias, path string) string { return "ssh://" + alias + "/" + path + ".git" }
