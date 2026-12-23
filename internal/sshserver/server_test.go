package sshserver

import (
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/pem"
	"io"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jonboulle/clockwork"
	"golang.org/x/crypto/ssh"

	"github.com/hyperspike/gitdb/internal/auth"
)

func TestParseCommand(t *testing.T) {
	for cmd, want := range map[string][2]string{
		"git-upload-pack '/acme/api.git'":   {"git-upload-pack", "/acme/api.git"},
		"git-receive-pack 'acme/api.git'":   {"git-receive-pack", "acme/api.git"},
		"git upload-pack '/acme/api'":       {"git-upload-pack", "/acme/api"},
		"git-upload-pack acme/api.git":      {"git-upload-pack", "acme/api.git"},
		`git-upload-pack 'it'\''s'`:         {"git-upload-pack", "it's"},
		`git-upload-pack 'a'\!'b'`:          {"git-upload-pack", "a!b"},
		"git-upload-archive 'acme/api.git'": {},
		"ls /":                              {},
		"git-upload-pack":                   {},
		"git-upload-pack 'unterminated":     {},
		"git-upload-pack a b":               {},
		"git-upload-pack 'a'x'b'":           {},
		"git-upload-pack ''":                {},
	} {
		svc, path, err := ParseCommand(cmd)
		if want == ([2]string{}) {
			if err == nil {
				t.Errorf("%q: parsed as %q %q", cmd, svc, path)
			}
			continue
		}
		if err != nil || svc != want[0] || path != want[1] {
			t.Errorf("%q: got %q %q %v, want %q", cmd, svc, path, err, want)
		}
	}
}

func TestParseLFS(t *testing.T) {
	for cmd, want := range map[string][2]string{
		"git-lfs-authenticate /acme/api.git download":        {"/acme/api.git", "download"},
		"git-lfs-authenticate 'acme/api.git' upload":         {"acme/api.git", "upload"},
		"git-lfs-authenticate acme/api.git download 0123abc": {"acme/api.git", "download"},
		"git-lfs-authenticate 'a b' upload":                  {"a b", "upload"},
		"git-lfs-authenticate acme/api.git":                  {},
		"git-lfs-authenticate acme/api.git delete":           {},
		"git-lfs-authenticate acme/api.git upload a b":       {},
		"git-lfs-authenticate '' upload":                     {},
		"git-lfs-authenticate 'acme upload":                  {},
		"git-lfs-authenticate":                               {},
	} {
		path, op, err := parseLFS(cmd)
		if want == ([2]string{}) != (err != nil) || path != want[0] || op != want[1] {
			t.Errorf("%q: got %q %q %v, want %q", cmd, path, op, err, want)
		}
	}
}

func TestSourceAllowed(t *testing.T) {
	addr := &net.TCPAddr{IP: net.ParseIP("192.0.2.7"), Port: 1}
	for list, want := range map[string]bool{
		"192.0.2.7":                  true,
		"192.0.2.0/24":               true,
		"10.0.0.0/8, 192.0.2.0/28":   true,
		"10.0.0.0/8":                 false,
		"192.0.2.8":                  false,
		"garbage":                    false,
		"2001:db8::/32,192.0.2.7/32": true,
	} {
		if got := sourceAllowed(list, addr); got != want {
			t.Errorf("%q: %v", list, got)
		}
	}
}

// fakeStore knows one SSH key.
type fakeStore struct{ fp []byte }

func (f fakeStore) LookupCredential(_ context.Context, lookup []byte) (auth.Principal, bool, error) {
	if string(lookup) != string(f.fp) {
		return auth.Principal{}, false, nil
	}
	return auth.Principal{ID: 1, CredentialID: 2, Kind: "user", Method: "ssh_key"}, true, nil
}
func (fakeStore) LookupSSHCA(context.Context, string) (auth.SSHCA, bool, error) {
	return auth.SSHCA{}, false, nil
}
func (fakeStore) LookupCertUser(context.Context, int64, string, string, int64) (int64, bool, bool, error) {
	return 0, false, false, nil
}
func (fakeStore) TouchCredential(context.Context, int64) error { return nil }
func (fakeStore) EffectiveRole(context.Context, int64, int64, *auth.Principal) (auth.Role, error) {
	return auth.Read, nil
}

// handler runs each command until release is closed, then echoes what it was asked.
type handler struct {
	started chan struct{}
	release chan struct{}
}

func (h *handler) ServeGit(_ context.Context, req Request, rw io.ReadWriter, _ io.Writer) int {
	if h.started != nil {
		h.started <- struct{}{}
	}
	if h.release != nil {
		<-h.release
	}
	_, _ = io.WriteString(rw, req.Service+" "+req.Path+" "+req.GitProtocol+"\n")
	return 0
}

type testServer struct {
	srv     *Server
	addr    string
	client  ssh.Signer
	keyFile string // the client key, for the OpenSSH client
	host    ssh.Signer
	next    ssh.Signer
}

func ed25519Signer(t *testing.T) (ssh.Signer, *pem.Block) {
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	s, _ := ssh.NewSignerFromKey(priv)
	blk, err := ssh.MarshalPrivateKey(priv, "")
	if err != nil {
		t.Fatal(err)
	}
	return s, blk
}

func start(t *testing.T, h Handler) *testServer {
	t.Helper()
	ts := &testServer{}
	ts.host, _ = ed25519Signer(t)
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	ts.next, _ = ssh.NewSignerFromKey(priv)
	var blk *pem.Block
	ts.client, blk = ed25519Signer(t)
	ts.keyFile = filepath.Join(t.TempDir(), "id")
	if err := os.WriteFile(ts.keyFile, pem.EncodeToMemory(blk), 0o600); err != nil {
		t.Fatal(err)
	}
	fp := sha256.Sum256(ts.client.PublicKey().Marshal())
	clock := clockwork.NewRealClock()
	srv, err := New(Config{
		HostKeys: []ssh.Signer{ts.host}, Announce: []ssh.Signer{ts.next},
		Auth: auth.NewAuthenticator(fakeStore{fp: fp[:]}, time.Minute, clock), Handler: h,
		Log: slog.New(slog.DiscardHandler), Clock: clock, ClockSkew: time.Minute,
	})
	if err != nil {
		t.Fatal(err)
	}
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ts.srv, ts.addr = srv, lis.Addr().String()
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
	})
	return ts
}

func (ts *testServer) dial(_ *testing.T, user string, key ssh.Signer) (*ssh.Client, error) {
	return ssh.Dial("tcp", ts.addr, &ssh.ClientConfig{
		User: user, Auth: []ssh.AuthMethod{ssh.PublicKeys(key)},
		HostKeyCallback: ssh.FixedHostKey(ts.host.PublicKey()), Timeout: 5 * time.Second,
	})
}

func TestSessions(t *testing.T) {
	ts := start(t, &handler{})
	other, _ := ed25519Signer(t)
	if _, err := ts.dial(t, "git", other); err == nil {
		t.Fatal("unknown key accepted")
	}
	if _, err := ts.dial(t, "root", ts.client); err == nil {
		t.Fatal("user root accepted")
	}
	cl, err := ts.dial(t, "git", ts.client)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cl.Close() }()

	s, err := cl.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Setenv("GIT_PROTOCOL", "version=2"); err != nil {
		t.Fatal(err)
	}
	if err := s.Setenv("LD_PRELOAD", "/tmp/x.so"); err == nil {
		t.Fatal("arbitrary env accepted")
	}
	if err := s.RequestPty("xterm", 80, 24, ssh.TerminalModes{}); err == nil {
		t.Fatal("pty accepted")
	}
	out, err := s.Output("git-upload-pack '/acme/api.git'")
	if err != nil || string(out) != "git-upload-pack /acme/api.git version=2\n" {
		t.Fatalf("exec: %q %v", out, err)
	}

	s, _ = cl.NewSession()
	if err := s.Run("rm -rf /"); err == nil {
		t.Fatal("arbitrary command succeeded")
	}
	if ok, _, _ := cl.SendRequest("tcpip-forward", true, ssh.Marshal(struct {
		Addr string
		Port uint32
	}{"127.0.0.1", 0})); ok {
		t.Fatal("port forwarding accepted")
	}
	if _, err := cl.Dial("tcp", "127.0.0.1:22"); err == nil {
		t.Fatal("direct-tcpip accepted")
	}
}

// Drain (design §10.3): running commands finish, new channels on existing connections and new
// connections are refused.
func TestDrain(t *testing.T) {
	h := &handler{started: make(chan struct{}, 1), release: make(chan struct{})}
	ts := start(t, h)
	cl, err := ts.dial(t, "git", ts.client)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cl.Close() }()
	s, _ := cl.NewSession()
	outc := make(chan string, 1)
	go func() {
		out, _ := s.Output("git-receive-pack 'acme/api'")
		outc <- string(out)
	}()
	<-h.started

	done := make(chan error, 1)
	go func() { done <- ts.srv.Shutdown(context.Background()) }()
	deadline := time.Now().Add(5 * time.Second)
	for {
		ts.srv.mu.Lock()
		draining := ts.srv.draining
		ts.srv.mu.Unlock()
		if draining {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("not draining")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, err := cl.NewSession(); err == nil {
		t.Fatal("new channel accepted while draining")
	}
	if _, err := ts.dial(t, "git", ts.client); err == nil {
		t.Fatal("new connection accepted while draining")
	}
	select {
	case err := <-done:
		t.Fatalf("shutdown returned with a command running: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	close(h.release)
	if out := <-outc; out != "git-receive-pack acme/api \n" {
		t.Fatalf("running command: %q", out)
	}
	// The command is over, but the client hasn't disconnected: it may still be handing output
	// to git, so the connection stays until it does, as sshd keeps it.
	select {
	case err := <-done:
		t.Fatalf("shutdown returned before the client disconnected: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	_ = cl.Close()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

// M3.S3: OpenSSH with UpdateHostKeys learns the announced key, which needs both the
// hostkeys-00 announcement and a valid hostkeys-prove-00 answer.
func TestHostKeyRotationOpenSSH(t *testing.T) {
	if _, err := exec.LookPath("ssh"); err != nil {
		t.Skip("no ssh client on PATH")
	}
	// OpenSSH may exit before the proof arrives if the command is over first, so the command
	// waits for it.
	proved := make(chan struct{})
	ts := start(t, &handler{started: make(chan struct{}, 1), release: proved})
	ts.srv.onProve = sync.OnceFunc(func() { close(proved) })
	dir := t.TempDir()

	host, port, _ := net.SplitHostPort(ts.addr)
	kh := filepath.Join(dir, "known_hosts")
	line := "[" + host + "]:" + port + " " + strings.TrimSpace(string(ssh.MarshalAuthorizedKey(ts.host.PublicKey()))) + "\n"
	if err := os.WriteFile(kh, []byte(line), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	args := []string{"-F", "/dev/null", "-i", ts.keyFile, "-o", "IdentitiesOnly=yes", "-o", "BatchMode=yes",
		"-o", "StrictHostKeyChecking=yes", "-o", "UserKnownHostsFile=" + kh, "-o", "UpdateHostKeys=yes",
		"-o", "HashKnownHosts=no", "-p", port, "git@" + host, "git-upload-pack 'a/b'"}
	cmd := exec.CommandContext(ctx, "ssh", args...) // #nosec G204 -- test
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("ssh: %v\n%s", err, out)
	}
	b, err := os.ReadFile(kh)
	if err != nil {
		t.Fatal(err)
	}
	next := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(ts.next.PublicKey())))
	if !strings.Contains(string(b), next) {
		t.Fatalf("known_hosts doesn't have the announced key:\n%s\nssh said:\n%s", b, out)
	}
}
