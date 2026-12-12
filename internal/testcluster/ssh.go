package testcluster

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/pem"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/crypto/ssh"
)

// writeSSHKey writes a new ed25519 private key in OpenSSH format and returns its signer.
func writeSSHKey(t testing.TB, file string) ssh.Signer {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	blk, err := ssh.MarshalPrivateKey(priv, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, pem.EncodeToMemory(blk), 0o600); err != nil {
		t.Fatal(err)
	}
	s, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// SSHAddr is router r's SSH listener, host:port.
func (c *Cluster) SSHAddr(r int) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.sshAddrs[r]
}

// SSHURL is router r's ssh:// URL for path.
func (c *Cluster) SSHURL(r int, path string) string {
	return "ssh://git@" + c.SSHAddr(r) + "/" + path + ".git"
}

// NewSSHKey writes a fresh client key into a temp dir and returns its file and signer.
func (c *Cluster) NewSSHKey() (string, ssh.Signer) {
	c.t.Helper()
	f := filepath.Join(c.t.TempDir(), "id_ed25519")
	return f, writeSSHKey(c.t, f)
}

// SSHKey creates user (if needed) with role on org, registers a new SSH key for them with
// scope (JSON, "" for none), and returns the private key file.
func (c *Cluster) SSHKey(user, org, role, scope string) string {
	c.t.Helper()
	ctx := context.Background()
	pid := c.User(user, org, role)
	f, s := c.NewSSHKey()
	pub := s.PublicKey().Marshal()
	fp := sha256.Sum256(pub)
	if scope == "" {
		scope = "{}"
	}
	if _, err := c.DB.Super.Exec(ctx, `INSERT INTO credentials (principal_id, kind, lookup, public_key, scope)
		VALUES ($1, 'ssh_key', $2, $3, $4)`, pid, fp[:], pub, scope); err != nil {
		c.t.Fatal(err)
	}
	return f
}

// User creates user if missing, grants role on org when role is set, and returns its id.
func (c *Cluster) User(user, org, role string) int64 {
	c.t.Helper()
	ctx := context.Background()
	var pid int64
	if err := c.DB.Super.QueryRow(ctx, `INSERT INTO principals (kind, name) VALUES ('user', $1)
		ON CONFLICT (name) DO UPDATE SET name = EXCLUDED.name RETURNING id`, user).Scan(&pid); err != nil {
		c.t.Fatal(err)
	}
	if role != "" {
		if _, err := c.DB.Super.Exec(ctx, `INSERT INTO grants (principal_id, org_id, role)
			SELECT $1, id, $3 FROM orgs WHERE name = $2`, pid, org, role); err != nil {
			c.t.Fatal(err)
		}
	}
	return pid
}

// SSHCommand is a core.sshCommand value that logs in with keyFile and trusts any host key.
// Extra ssh options (e.g. "-o CertificateFile=...") are appended.
func SSHCommand(keyFile string, extra ...string) string {
	return fmt.Sprintf("ssh -F /dev/null -i %s -o IdentitiesOnly=yes -o BatchMode=yes -o StrictHostKeyChecking=no "+
		"-o UserKnownHostsFile=/dev/null -o LogLevel=ERROR %s", keyFile, strings.Join(extra, " "))
}
