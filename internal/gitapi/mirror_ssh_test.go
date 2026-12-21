package gitapi

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"golang.org/x/crypto/ssh"
	"google.golang.org/grpc/codes"

	gitv1 "github.com/hyperspike/gitdb/api/gen/gitdb/git/v1"
	"github.com/hyperspike/gitdb/internal/egress"
	nodev1 "github.com/hyperspike/gitdb/internal/gen/gitdb/node/v1"
	"github.com/hyperspike/gitdb/internal/gitexec"
	"github.com/hyperspike/gitdb/internal/keys"
)

// sshGitServer serves the bare repos under root over SSH to the holder of client's key:
// git-upload-pack and git-receive-pack only. It returns its port and its host key.
func sshGitServer(t *testing.T, root string, client ssh.PublicKey) (int, ssh.PublicKey) {
	t.Helper()
	_, hk, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	hs, err := ssh.NewSignerFromKey(hk)
	if err != nil {
		t.Fatal(err)
	}
	cfg := &ssh.ServerConfig{PublicKeyCallback: func(c ssh.ConnMetadata, k ssh.PublicKey) (*ssh.Permissions, error) {
		if c.User() != "git" || !bytes.Equal(k.Marshal(), client.Marshal()) {
			return nil, fmt.Errorf("no")
		}
		return nil, nil
	}}
	cfg.AddHostKey(hs)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go serveSSHGit(c, cfg, root)
		}
	}()
	return ln.Addr().(*net.TCPAddr).Port, hs.PublicKey()
}

func serveSSHGit(c net.Conn, cfg *ssh.ServerConfig, root string) {
	defer func() { _ = c.Close() }()
	_, chans, reqs, err := ssh.NewServerConn(c, cfg)
	if err != nil {
		return
	}
	go ssh.DiscardRequests(reqs)
	for nc := range chans {
		ch, creqs, err := nc.Accept()
		if err != nil {
			continue
		}
		go func() {
			defer func() { _ = ch.Close() }()
			for r := range creqs {
				if r.Type != "exec" {
					_ = r.Reply(r.Type == "env", nil)
					continue
				}
				var p struct{ Cmd string }
				_ = ssh.Unmarshal(r.Payload, &p)
				verb, path, _ := strings.Cut(p.Cmd, " ")
				path = strings.Trim(path, "'")
				_ = r.Reply(true, nil)
				code := uint32(0)
				if verb != "git-upload-pack" && verb != "git-receive-pack" {
					code = 1
				} else if err := clientGit.Run(context.Background(), gitexec.Cmd{Args: []string{strings.TrimPrefix(verb, "git-"), filepath.Join(root, path)},
					Stdin: ch, Stdout: ch}); err != nil {
					code = 1
				}
				_, _ = ch.SendRequest("exit-status", false, ssh.Marshal(struct{ C uint32 }{code}))
				return
			}
		}()
	}
}

func TestMirrorSSH(t *testing.T) {
	f := newFixture(t)
	root := t.TempDir()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	cpub, err := ssh.NewPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	port, hostKey := sshGitServer(t, root, cpub)
	block, err := ssh.MarshalPrivateKey(priv, "")
	if err != nil {
		t.Fatal(err)
	}
	secrets := t.TempDir()
	if err := os.MkdirAll(filepath.Join(secrets, "mirrors"), 0o700); err != nil {
		t.Fatal(err)
	}
	js, _ := json.Marshal(map[string]string{"key": string(pem.EncodeToMemory(block))})
	if err := os.WriteFile(filepath.Join(secrets, "mirrors", "deploy"), js, 0o600); err != nil {
		t.Fatal(err)
	}
	loop := []netip.Prefix{netip.MustParsePrefix("127.0.0.1/32")}
	serve := func(allow []netip.Prefix, ports ...int) {
		f.config = func(c *Config) {
			c.MirrorConcurrency = 2
			c.Egress = egress.Policy{Allow: allow, Ports: ports}
			c.Secrets, c.SecretPrefix = keys.FileSecrets{Dir: secrets}, "mirrors"
		}
		f.serve()
	}
	serve(loop, port)

	up := filepath.Join(root, "up.git")
	git(t, root, "clone", "-q", "--bare", f.work, up)
	other := t.TempDir()
	git(t, other, "clone", "-q", up, ".")
	git(t, other, "commit", "-q", "--allow-empty", "-m", "over ssh")
	next := git(t, other, "rev-parse", "HEAD")
	git(t, other, "push", "-q", "origin", "HEAD:refs/heads/main")

	hostLine := "[127.0.0.1]:" + strconv.Itoa(port) + " " + strings.TrimSpace(string(ssh.MarshalAuthorizedKey(hostKey)))
	cred := &gitv1.MirrorCredential{SecretRef: "mirrors/deploy#key"}
	rem := func(url string, known ...string) *gitv1.MirrorRemote {
		return &gitv1.MirrorRemote{Url: url, Credential: cred, KnownHosts: known}
	}
	url := "ssh://git@127.0.0.1:" + strconv.Itoa(port) + "/up.git"
	fetch := func(r *gitv1.MirrorRemote) (*nodev1.ComputeResult, []byte, error) {
		return f.compute(&nodev1.ComputeHeader{Op: &nodev1.ComputeHeader_MirrorFetch{MirrorFetch: &gitv1.FetchMirrorRequest{
			Remote: r, Refspecs: []string{"+refs/heads/main:refs/heads/main"}}}})
	}
	res, pack, err := fetch(rem(url, hostLine))
	if err != nil {
		t.Fatal(err)
	}
	if len(res.GetChanges()) != 1 || res.GetChanges()[0].GetNewTarget() != next || len(pack) == 0 {
		t.Fatalf("ssh fetch = %v (pack %d bytes)", res.GetChanges(), len(pack))
	}
	f.land(res, pack)

	// Push over ssh to another repo.
	down := filepath.Join(root, "down.git")
	git(t, root, "init", "-q", "--bare", down)
	pr, _, err := f.compute(&nodev1.ComputeHeader{Op: &nodev1.ComputeHeader_MirrorPush{MirrorPush: &gitv1.PushMirrorRequest{
		Remote: rem("ssh://git@127.0.0.1:"+strconv.Itoa(port)+"/down.git", hostLine), Refspecs: []string{"refs/heads/main:refs/heads/main"}}}})
	if err != nil || len(pr.GetPushed()) != 1 || pr.GetPushed()[0].GetStatus() != gitv1.MirrorRefStatus_STATUS_CREATED {
		t.Fatalf("ssh push = %v, %v", pr.GetPushed(), err)
	}
	if got := git(t, down, "rev-parse", "refs/heads/main"); got != next {
		t.Fatalf("down's main = %s", got)
	}

	// The host key is checked, and required; another key or no key is refused.
	_, other2, _ := ed25519.GenerateKey(rand.Reader)
	ok2, _ := ssh.NewSignerFromKey(other2)
	wrong := "[127.0.0.1]:" + strconv.Itoa(port) + " " + strings.TrimSpace(string(ssh.MarshalAuthorizedKey(ok2.PublicKey())))
	if _, _, err := fetch(rem(url, wrong)); code(err) != codes.FailedPrecondition {
		t.Fatalf("a wrong host key: %v", err)
	}
	if _, _, err := fetch(rem(url)); code(err) != codes.InvalidArgument {
		t.Fatalf("no known_hosts: %v", err)
	}
	// Bad URLs, before git starts.
	for _, u := range []string{"git@127.0.0.1:up.git; id", "ssh://-oProxyCommand=id/x", "ssh://git:pw@127.0.0.1/up.git", "ssh://git@127.0.0.1/'up'.git"} {
		if _, _, err := fetch(rem(u, hostLine)); code(err) != codes.InvalidArgument {
			t.Errorf("url %q: %v", u, err)
		}
	}
	// The policy: the port must be allowed, and the loopback isn't by default.
	serve(loop)
	if _, _, err := fetch(rem(url, hostLine)); code(err) != codes.PermissionDenied {
		t.Fatalf("an unlisted ssh port: %v", err)
	}
	serve(nil, port)
	if _, _, err := fetch(rem(url, hostLine)); code(err) != codes.PermissionDenied {
		t.Fatalf("ssh to the loopback by default: %v", err)
	}
}
