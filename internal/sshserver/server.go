package sshserver

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/jonboulle/clockwork"
	"github.com/prometheus/client_golang/prometheus"
	"golang.org/x/crypto/ssh"

	"github.com/hyperspike/gitdb/internal/auth"
	"github.com/hyperspike/gitdb/internal/telemetry"
)

// Request is one git command a client asked to run.
type Request struct {
	// Service is "git-upload-pack", "git-receive-pack" or LFSAuthenticate.
	Service string
	// Operation is LFSAuthenticate's: "download" or "upload".
	Operation string
	// Path is the repository path as the client sent it, unquoted but not yet normalised.
	Path string
	// GitProtocol is the client's GIT_PROTOCOL environment variable, e.g. "version=2".
	GitProtocol string
	Principal   *auth.Principal
}

// Handler runs git commands. The router implements it.
type Handler interface {
	// ServeGit runs one command with the channel as its stdin and stdout and returns its exit
	// status, or a negative value to drop the whole connection without one. Messages for the
	// user go to stderr, which the ssh client prints.
	ServeGit(ctx context.Context, req Request, rw io.ReadWriter, stderr io.Writer) int
}

// Config configures a Server.
type Config struct {
	// HostKeys sign the handshake. Announce lists further keys, sent to clients only through
	// hostkeys-00@openssh.com ahead of a rotation (design §10.3, M3.S3).
	HostKeys []ssh.Signer
	Announce []ssh.Signer
	Auth     *auth.Authenticator
	Handler  Handler
	Log      *slog.Logger
	Clock    clockwork.Clock
	// ClockSkew is allowed either side of a certificate's validity window (clock_skew).
	ClockSkew time.Duration
	// Registerer receives the server's metrics; nil skips them.
	Registerer prometheus.Registerer
}

// handshakeTimeout bounds the key exchange and authentication of a new connection.
const handshakeTimeout = 30 * time.Second

// maxSessions bounds the concurrent channels on one connection; git opens one.
const maxSessions = 4

// Server is the SSH front door (design §10.3): git only, user "git", modern algorithms.
type Server struct {
	cfg  Config
	conf *ssh.ServerConfig
	m    metrics

	mu       sync.Mutex
	lis      map[net.Listener]struct{}
	conns    map[*conn]struct{}
	draining bool
	gone     chan struct{} // closed, and replaced, when a connection ends; guarded by mu

	onProve func() // test hook: called after answering hostkeys-prove-00
}

type metrics struct {
	authFail *prometheus.CounterVec
	sessions prometheus.Gauge
}

// New returns a Server.
func New(cfg Config) (*Server, error) {
	if len(cfg.HostKeys) == 0 {
		return nil, errors.New("sshserver: no host keys")
	}
	if cfg.Clock == nil {
		cfg.Clock = clockwork.NewRealClock()
	}
	s := &Server{cfg: cfg, lis: map[net.Listener]struct{}{}, conns: map[*conn]struct{}{}, gone: make(chan struct{})}
	s.m = metrics{
		authFail: prometheus.NewCounterVec(prometheus.CounterOpts{Name: "gitdb_ssh_auth_failures_total",
			Help: "SSH public key and certificate authentications refused, by reason."}, []string{"reason"}),
		sessions: prometheus.NewGauge(prometheus.GaugeOpts{Name: "gitdb_ssh_sessions_active",
			Help: "git commands running over SSH."}),
	}
	if cfg.Registerer != nil {
		cfg.Registerer.MustRegister(s.m.authFail, s.m.sessions)
	}
	s.conf = &ssh.ServerConfig{
		Config: ssh.Config{
			KeyExchanges: []string{ssh.KeyExchangeMLKEM768X25519, ssh.KeyExchangeCurve25519, "curve25519-sha256@libssh.org"},
			Ciphers:      []string{ssh.CipherChaCha20Poly1305, ssh.CipherAES256GCM, ssh.CipherAES128GCM},
			// AEAD ciphers carry their own integrity; this list only satisfies negotiation.
			MACs: []string{ssh.HMACSHA256ETM, ssh.HMACSHA512ETM},
		},
		PublicKeyAuthAlgorithms: []string{
			ssh.KeyAlgoED25519, ssh.KeyAlgoSKED25519,
			ssh.KeyAlgoECDSA256, ssh.KeyAlgoECDSA384, ssh.KeyAlgoECDSA521, ssh.KeyAlgoSKECDSA256,
			ssh.KeyAlgoRSASHA512, ssh.KeyAlgoRSASHA256,
			ssh.CertAlgoED25519v01, ssh.CertAlgoSKED25519v01,
			ssh.CertAlgoECDSA256v01, ssh.CertAlgoECDSA384v01, ssh.CertAlgoECDSA521v01, ssh.CertAlgoSKECDSA256v01,
			ssh.CertAlgoRSASHA512v01, ssh.CertAlgoRSASHA256v01,
		},
		PublicKeyCallback: s.authenticate,
		ServerVersion:     "SSH-2.0-gitdb",
		MaxAuthTries:      6,
	}
	for _, k := range cfg.HostKeys {
		s.conf.AddHostKey(hostSigner(k))
	}
	return s, nil
}

// hostSigner restricts an RSA host key to the SHA-2 signature algorithms.
func hostSigner(k ssh.Signer) ssh.Signer {
	if k.PublicKey().Type() != ssh.KeyAlgoRSA {
		return k
	}
	if as, ok := k.(ssh.AlgorithmSigner); ok {
		if ms, err := ssh.NewSignerWithAlgorithms(as, []string{ssh.KeyAlgoRSASHA512, ssh.KeyAlgoRSASHA256}); err == nil {
			return ms
		}
	}
	return k
}

// LoadHostKeys reads OpenSSH or PEM private keys from files.
func LoadHostKeys(files []string) ([]ssh.Signer, error) {
	var out []ssh.Signer
	for _, f := range files {
		b, err := os.ReadFile(f) // #nosec G304 -- operator-configured path
		if err != nil {
			return nil, fmt.Errorf("ssh host key: %w", err)
		}
		k, err := ssh.ParsePrivateKey(b)
		if err != nil {
			return nil, fmt.Errorf("ssh host key %s: %w", f, err)
		}
		out = append(out, k)
	}
	return out, nil
}

// principalExt carries the authenticated principal from the auth callback to the connection.
const principalExt = "gitdb-principal"

// errDenied is every authentication failure. Unknown keys, unknown CAs, bad certificates and
// disabled users look the same to the client (M3.S2).
var errDenied = errors.New("ssh: permission denied")

func (s *Server) authenticate(meta ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
	if meta.User() != "git" {
		s.m.authFail.WithLabelValues("user").Inc()
		return nil, errDenied
	}
	ctx, cancel := context.WithTimeout(context.Background(), handshakeTimeout)
	defer cancel()
	// Failures are rate-limited per address and per key (design §11.4). A client offers each
	// of its keys in turn, so each unknown one counts.
	limit := []string{auth.AddrKey(meta.RemoteAddr().String()), "key:" + ssh.FingerprintSHA256(key)}
	if s.cfg.Auth.Limiter().Blocked(limit...) {
		s.m.authFail.WithLabelValues("rate_limited").Inc()
		return nil, errDenied
	}
	var (
		p   *auth.Principal
		err error
	)
	if cert, ok := key.(*ssh.Certificate); ok {
		p, err = s.authCert(ctx, meta, cert)
	} else {
		fp := sha256.Sum256(key.Marshal())
		p, err = s.cfg.Auth.SSHKey(ctx, fp[:])
		if errors.Is(err, auth.ErrUnauthenticated) {
			s.m.authFail.WithLabelValues("unknown_key").Inc()
		}
	}
	if err != nil {
		if !errors.Is(err, auth.ErrUnauthenticated) && !errors.Is(err, errDenied) {
			s.cfg.Log.Error("ssh authenticate", "err", err)
		} else {
			s.cfg.Auth.Limiter().Failed(limit...)
		}
		return nil, errDenied
	}
	b, err := json.Marshal(p)
	if err != nil {
		return nil, errDenied
	}
	return &ssh.Permissions{Extensions: map[string]string{principalExt: string(b)}}, nil
}

// authCert checks a user certificate from a trusted CA (design §11.2, M3.S2).
func (s *Server) authCert(ctx context.Context, meta ssh.ConnMetadata, cert *ssh.Certificate) (*auth.Principal, error) {
	fail := func(reason string) (*auth.Principal, error) {
		s.m.authFail.WithLabelValues(reason).Inc()
		return nil, errDenied
	}
	if cert.CertType != ssh.UserCert {
		return fail("cert_type")
	}
	ca, err := s.cfg.Auth.SSHCA(ctx, ssh.FingerprintSHA256(cert.SignatureKey))
	if err != nil {
		return nil, err
	}
	if ca == nil || string(ca.Key) != string(cert.SignatureKey.Marshal()) {
		return fail("unknown_ca")
	}
	// force-command would have the certificate choose what runs; GitDB only runs git.
	if _, ok := cert.CriticalOptions["force-command"]; ok {
		return fail("force_command")
	}
	if src, ok := cert.CriticalOptions["source-address"]; ok && !sourceAllowed(src, meta.RemoteAddr()) {
		return fail("source_address")
	}
	now := s.cfg.Clock.Now()
	after := time.Unix(int64(min(cert.ValidAfter, 1<<62)), 0)   // #nosec G115 -- clamped
	before := time.Unix(int64(min(cert.ValidBefore, 1<<62)), 0) // #nosec G115 -- clamped
	if now.Add(s.cfg.ClockSkew).Before(after) || !now.Add(-s.cfg.ClockSkew).Before(before) {
		return fail("expired")
	}
	// CertChecker verifies the CA's signature and rejects critical options other than
	// source-address. Its clock is pinned inside the window we already checked with skew.
	at := now
	if at.Before(after) {
		at = after
	}
	if !at.Before(before) {
		at = before.Add(-time.Second)
	}
	checker := &ssh.CertChecker{
		IsUserAuthority:          func(k ssh.PublicKey) bool { return string(k.Marshal()) == string(ca.Key) },
		SupportedCriticalOptions: []string{"source-address"},
		Clock:                    func() time.Time { return at },
	}
	for _, name := range cert.ValidPrincipals {
		if err := checker.CheckCert(name, cert); err != nil {
			return fail("cert_invalid")
		}
		p, err := s.cfg.Auth.SSHCertUser(ctx, ca, name, cert.KeyId, cert.Serial)
		if errors.Is(err, auth.ErrUnauthenticated) {
			continue
		}
		return p, err
	}
	return fail("cert_principal")
}

// sourceAllowed checks a certificate's source-address option: a comma-separated list of
// addresses and CIDR blocks.
func sourceAllowed(list string, addr net.Addr) bool {
	tcp, ok := addr.(*net.TCPAddr)
	if !ok {
		return false
	}
	for entry := range strings.SplitSeq(list, ",") {
		entry = strings.TrimSpace(entry)
		if !strings.Contains(entry, "/") {
			if ip := net.ParseIP(entry); ip != nil && ip.Equal(tcp.IP) {
				return true
			}
			continue
		}
		if _, n, err := net.ParseCIDR(entry); err == nil && n.Contains(tcp.IP) {
			return true
		}
	}
	return false
}

// Serve accepts connections on lis until it is closed or Shutdown is called.
func (s *Server) Serve(lis net.Listener) error {
	s.mu.Lock()
	if s.draining {
		s.mu.Unlock()
		_ = lis.Close()
		return nil
	}
	s.lis[lis] = struct{}{}
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.lis, lis)
		s.mu.Unlock()
	}()
	for {
		nc, err := lis.Accept()
		if err != nil {
			s.mu.Lock()
			draining := s.draining
			s.mu.Unlock()
			if draining || errors.Is(err, net.ErrClosed) {
				return nil
			}
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() {
				time.Sleep(50 * time.Millisecond)
				continue
			}
			return err
		}
		go s.serveConn(nc)
	}
}

// Shutdown drains (design §10.3): it stops accepting connections and refuses new channels on
// existing ones. Running commands finish, and then, as with sshd, each client disconnects
// itself: closing first would cut OpenSSH off while it still holds output for git, and the
// clone fails with "closed by remote host" (found by the M4.D1 front-door test). When ctx ends
// first, it closes every connection.
func (s *Server) Shutdown(ctx context.Context) error {
	s.mu.Lock()
	s.draining = true
	for l := range s.lis {
		_ = l.Close()
	}
	s.mu.Unlock()
	for {
		s.mu.Lock()
		left, gone := len(s.conns), s.gone
		s.mu.Unlock()
		if left == 0 {
			return nil
		}
		select {
		case <-gone:
		case <-ctx.Done():
			s.mu.Lock()
			for c := range s.conns {
				_ = c.sc.Close()
			}
			s.mu.Unlock()
			return nil
		}
	}
}

type conn struct {
	sc     *ssh.ServerConn
	p      *auth.Principal
	active int // sessions running; guarded by Server.mu
}

func (s *Server) serveConn(nc net.Conn) {
	_ = nc.SetDeadline(time.Now().Add(handshakeTimeout))
	sc, chans, reqs, err := ssh.NewServerConn(nc, s.conf)
	if err != nil {
		_ = nc.Close()
		return
	}
	_ = nc.SetDeadline(time.Time{})
	c := &conn{sc: sc}
	if err := json.Unmarshal([]byte(sc.Permissions.Extensions[principalExt]), &c.p); err != nil || c.p == nil {
		_ = sc.Close()
		return
	}
	s.mu.Lock()
	if s.draining {
		s.mu.Unlock()
		_ = sc.Close()
		return
	}
	s.conns[c] = struct{}{}
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.conns, c)
		close(s.gone)
		s.gone = make(chan struct{})
		s.mu.Unlock()
		_ = sc.Close()
	}()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go s.globalRequests(sc, reqs)
	s.announceHostKeys(sc)
	for nch := range chans {
		if nch.ChannelType() != "session" {
			_ = nch.Reject(ssh.UnknownChannelType, "only session channels are supported")
			continue
		}
		s.mu.Lock()
		switch {
		case s.draining:
			s.mu.Unlock()
			_ = nch.Reject(ssh.ResourceShortage, "server is shutting down; retry")
			continue
		case c.active >= maxSessions:
			s.mu.Unlock()
			_ = nch.Reject(ssh.ResourceShortage, "too many sessions on this connection")
			continue
		}
		c.active++
		s.mu.Unlock()
		go func() {
			defer func() {
				s.mu.Lock()
				c.active--
				s.mu.Unlock()
			}()
			s.session(ctx, c, nch)
		}()
	}
}

// session serves one channel: an optional GIT_PROTOCOL env request, then one exec.
func (s *Server) session(ctx context.Context, c *conn, nch ssh.NewChannel) {
	ch, reqs, err := nch.Accept()
	if err != nil {
		return
	}
	defer func() { _ = ch.Close() }()
	var gitProtocol string
	for req := range reqs {
		switch req.Type {
		case "env":
			var kv struct{ Name, Value string }
			ok := ssh.Unmarshal(req.Payload, &kv) == nil && kv.Name == "GIT_PROTOCOL" && validGitProtocol(kv.Value)
			if ok {
				gitProtocol = kv.Value
			}
			_ = req.Reply(ok, nil)
		case "exec":
			var cmd struct{ Command string }
			if err := ssh.Unmarshal(req.Payload, &cmd); err != nil {
				_ = req.Reply(false, nil)
				continue
			}
			_ = req.Reply(true, nil)
			go ssh.DiscardRequests(reqs)
			s.exec(ctx, c, ch, cmd.Command, gitProtocol)
			return
		case "shell":
			// No shell, but say who the key belongs to, as `ssh -T` users expect.
			_ = req.Reply(true, nil)
			go ssh.DiscardRequests(reqs)
			_, _ = fmt.Fprintf(ch.Stderr(), "gitdb: authenticated, but shell access is not provided.\n")
			exit(ch, 1)
			return
		default:
			// pty-req, x11-req, subsystem, auth-agent-req@openssh.com, ...
			if req.WantReply {
				_ = req.Reply(false, nil)
			}
		}
	}
}

func (s *Server) exec(ctx context.Context, c *conn, ch ssh.Channel, command, gitProtocol string) {
	req := Request{GitProtocol: gitProtocol}
	var err error
	name, _, _ := strings.Cut(command, " ")
	switch name {
	case LFSAuthenticate:
		req.Service = LFSAuthenticate
		req.Path, req.Operation, err = parseLFS(command)
	case lfsTransfer:
		// Git LFS wholly over SSH, which git-lfs asks for first. It goes on to
		// git-lfs-authenticate when it's told there is no such command.
		NoCommand(ch.Stderr(), name)
		exit(ch, ExitNoCommand)
		return
	default:
		req.Service, req.Path, err = ParseCommand(command)
	}
	if err != nil {
		_, _ = fmt.Fprintf(ch.Stderr(), "gitdb: %v\n", err)
		exit(ch, 1)
		return
	}
	s.m.sessions.Inc()
	defer s.m.sessions.Dec()
	p := *c.p
	ctx = telemetry.WithUserAgent(telemetry.WithClientAddr(ctx, c.sc.RemoteAddr().String()), string(c.sc.ClientVersion()))
	req.Principal = &p
	status := s.cfg.Handler.ServeGit(ctx, req, ch, ch.Stderr())
	if status < 0 {
		_ = c.sc.Close() // the handler wants the client to see the connection die
		return
	}
	exit(ch, status)
}

// exit ends a command as sshd does: EOF on stdout, then the exit status. The caller closes.
func exit(ch ssh.Channel, status int) {
	_ = ch.CloseWrite()
	_, _ = ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{uint32(max(status, 0))})) // #nosec G115 -- non-negative
}

// validGitProtocol accepts GIT_PROTOCOL values git sends: colon-separated key[=value] pairs.
func validGitProtocol(v string) bool {
	if len(v) > 256 {
		return false
	}
	for _, r := range v {
		alnum := r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9'
		if !alnum && !strings.ContainsRune(":=._-", r) {
			return false
		}
	}
	return true
}

// LFSAuthenticate is the command git-lfs runs to learn where a repo's files are over HTTPS, and
// what to send there.
const LFSAuthenticate = "git-lfs-authenticate"

const lfsTransfer = "git-lfs-transfer"

// ExitNoCommand is a shell's status for a command that isn't there. git-lfs looks for it, or for
// NoCommand's words, to go on without the command rather than fail.
const ExitNoCommand = 127

// NoCommand says there is no command name, as a shell does.
func NoCommand(stderr io.Writer, name string) { _, _ = fmt.Fprintf(stderr, "%s: not found\n", name) }

// parseLFS parses git-lfs-authenticate <path> <operation>, the path quoted or not. Old clients
// add an object id, which is ignored.
func parseLFS(cmd string) (path, operation string, err error) {
	rest := strings.TrimSpace(strings.TrimPrefix(cmd, LFSAuthenticate))
	end := strings.IndexByte(rest, ' ')
	if strings.HasPrefix(rest, "'") {
		end = strings.LastIndexByte(rest, '\'') + 1 // no operation or object id has a quote
	}
	if end <= 0 {
		return "", "", fmt.Errorf("%s needs a repository and an operation", LFSAuthenticate)
	}
	path, err = unquote(rest[:end])
	if err != nil || path == "" {
		return "", "", fmt.Errorf("bad repository path in %q", LFSAuthenticate)
	}
	words := strings.Fields(rest[end:])
	if len(words) == 0 || len(words) > 2 || words[0] != "download" && words[0] != "upload" {
		return "", "", fmt.Errorf("%s: the operation is download or upload", LFSAuthenticate)
	}
	return path, words[0], nil
}

// ParseCommand parses the exec command git sends: git-upload-pack '<path>' or
// git-receive-pack '<path>', also in the "git upload-pack" spelling, with the path quoted
// the way git's sq_quote does it or not at all.
func ParseCommand(cmd string) (service, path string, err error) {
	for _, svc := range []string{"git-upload-pack", "git-receive-pack"} {
		for _, spelling := range []string{svc, strings.Replace(svc, "-", " ", 1)} {
			if rest, ok := strings.CutPrefix(cmd, spelling+" "); ok {
				p, err := unquote(strings.TrimSpace(rest))
				if err != nil || p == "" {
					return "", "", fmt.Errorf("bad repository path in %q", svc)
				}
				return svc, p, nil
			}
		}
	}
	return "", "", errors.New("only git-upload-pack, git-receive-pack and git-lfs-authenticate are supported")
}

// unquote undoes git's sq_quote: 'a'\”b' is a'b. An unquoted word is returned as is.
func unquote(s string) (string, error) {
	if !strings.HasPrefix(s, "'") {
		if strings.ContainsAny(s, " '\"\\") {
			return "", errors.New("bad quoting")
		}
		return s, nil
	}
	var b strings.Builder
	for len(s) > 0 {
		if s[0] != '\'' {
			return "", errors.New("bad quoting")
		}
		end := strings.IndexByte(s[1:], '\'')
		if end < 0 {
			return "", errors.New("unterminated quote")
		}
		b.WriteString(s[1 : 1+end])
		s = s[2+end:]
		if s == "" {
			break
		}
		// Between quoted parts git writes \' or \! unquoted.
		if len(s) < 2 || s[0] != '\\' || (s[1] != '\'' && s[1] != '!') {
			return "", errors.New("bad quoting")
		}
		b.WriteByte(s[1])
		s = s[2:]
	}
	return b.String(), nil
}

// announceHostKeys sends hostkeys-00@openssh.com with every host key, current and announced,
// so OpenSSH clients with UpdateHostKeys learn upcoming keys before a rotation (M3.S3).
// x/crypto/ssh doesn't send it by itself.
func (s *Server) announceHostKeys(sc *ssh.ServerConn) {
	var payload []byte
	for _, k := range s.allHostKeys() {
		payload = append(payload, ssh.Marshal(struct{ Key []byte }{k.PublicKey().Marshal()})...)
	}
	_, _, _ = sc.SendRequest("hostkeys-00@openssh.com", false, payload)
}

func (s *Server) allHostKeys() []ssh.Signer {
	return append(append([]ssh.Signer(nil), s.cfg.HostKeys...), s.cfg.Announce...)
}

// globalRequests answers hostkeys-prove-00@openssh.com and refuses everything else
// (tcpip-forward and the like).
func (s *Server) globalRequests(sc *ssh.ServerConn, reqs <-chan *ssh.Request) {
	for req := range reqs {
		if req.Type != "hostkeys-prove-00@openssh.com" {
			if req.WantReply {
				_ = req.Reply(false, nil)
			}
			continue
		}
		reply, ok := s.proveHostKeys(sc.SessionID(), req.Payload)
		_ = req.Reply(ok, reply)
		if s.onProve != nil {
			s.onProve()
		}
	}
}

// proveHostKeys signs, for each requested key, "hostkeys-prove-00@openssh.com" || session id
// || key blob, as OpenSSH's PROTOCOL file specifies.
func (s *Server) proveHostKeys(sessionID, payload []byte) ([]byte, bool) {
	byBlob := map[string]ssh.Signer{}
	for _, k := range s.allHostKeys() {
		byBlob[string(k.PublicKey().Marshal())] = k
	}
	var reply []byte
	for len(payload) > 0 {
		var item struct {
			Key  []byte
			Rest []byte `ssh:"rest"`
		}
		if err := ssh.Unmarshal(payload, &item); err != nil {
			return nil, false
		}
		payload = item.Rest
		k, ok := byBlob[string(item.Key)]
		if !ok {
			return nil, false
		}
		data := ssh.Marshal(struct {
			Name      string
			SessionID []byte
			Key       []byte
		}{"hostkeys-prove-00@openssh.com", sessionID, item.Key})
		sig, err := sign(k, data)
		if err != nil {
			return nil, false
		}
		reply = append(reply, ssh.Marshal(struct{ Sig []byte }{ssh.Marshal(sig)})...)
	}
	return reply, true
}

func sign(k ssh.Signer, data []byte) (*ssh.Signature, error) {
	if as, ok := k.(ssh.AlgorithmSigner); ok && k.PublicKey().Type() == ssh.KeyAlgoRSA {
		return as.SignWithAlgorithm(rand.Reader, data, ssh.KeyAlgoRSASHA512)
	}
	return k.Sign(rand.Reader, data)
}
