package egress

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"
)

// SSH remotes (M6.X1). git runs core.sshCommand for ssh:// remotes; gitdb's is this binary
// itself, as a pipe (PipeArg): it connects to the calling node's SSHBridge on the loopback
// and copies git's stdin and stdout over it. The bridge does the SSH: it checks that git asks
// for the remote the request named, dials it by the Policy, checks the host key against the
// request's known hosts, authenticates with the request's key and runs git's command. So git
// never dials out, and no SSH key or host key ever reaches a file or an argument.

// PipeArg is the first argument that makes a gitdb binary the SSH pipe.
const PipeArg = "__gitdb-ssh-pipe"

func init() {
	if len(os.Args) > 1 && os.Args[1] == PipeArg {
		os.Exit(runPipe(os.Args[2:], os.Stdin, os.Stdout, os.Stderr))
	}
}

// pipeRequest is what the pipe sends the bridge first.
type pipeRequest struct {
	Token string   `json:"token"`
	Args  []string `json:"args"`
	// Protocol is git's GIT_PROTOCOL (v2), which OpenSSH would SendEnv.
	Protocol string `json:"protocol,omitempty"`
}

// runPipe is the pipe: args are the bridge's address and token, then git's ssh arguments.
func runPipe(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) < 3 {
		_, _ = fmt.Fprintln(stderr, "gitdb ssh pipe: usage: <addr> <token> <ssh args>")
		return 255
	}
	ap, err := netip.ParseAddrPort(args[0])
	if err != nil || !ap.Addr().IsLoopback() {
		_, _ = fmt.Fprintln(stderr, "gitdb ssh pipe: the bridge is on the loopback")
		return 255
	}
	c, err := net.Dial("tcp", ap.String()) // #nosec G704 -- the node's own bridge, on the loopback (checked above)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "gitdb ssh pipe:", err)
		return 255
	}
	defer func() { _ = c.Close() }()
	if err := json.NewEncoder(c).Encode(pipeRequest{Token: args[1], Args: args[2:], Protocol: os.Getenv("GIT_PROTOCOL")}); err != nil {
		_, _ = fmt.Fprintln(stderr, "gitdb ssh pipe:", err)
		return 255
	}
	br := bufio.NewReader(c)
	line, err := br.ReadString('\n')
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "gitdb ssh pipe: the bridge closed:", err)
		return 255
	}
	if line != "ok\n" {
		_, _ = fmt.Fprint(stderr, "gitdb: ", strings.TrimPrefix(line, "error: "))
		return 255
	}
	go func() {
		_, _ = io.Copy(c, stdin)
		if tc, ok := c.(*net.TCPConn); ok {
			_ = tc.CloseWrite()
		}
	}()
	if _, err := io.Copy(stdout, br); err != nil {
		return 255
	}
	return 0
}

// SSHTarget is the one remote a bridge reaches.
type SSHTarget struct {
	Host string
	Port int
	User string
	// Path is the repo path git must name, as the URL has it.
	Path string
}

// SSHBridge serves one mirror call's pipes.
type SSHBridge struct {
	// Command is core.sshCommand for git: this binary as the pipe.
	Command string

	d       Dialer
	target  SSHTarget
	auth    []ssh.AuthMethod
	hostKey ssh.HostKeyCallback
	ln      net.Listener
	token   string
	wg      sync.WaitGroup
	mu      sync.Mutex
	denied  []string
	conns   map[io.Closer]bool
}

// StartSSHBridge starts a bridge to target. hostKey checks the server's key (required);
// signer, when set, authenticates.
func StartSSHBridge(d Dialer, target SSHTarget, signer ssh.Signer, hostKey ssh.HostKeyCallback) (*SSHBridge, error) {
	if hostKey == nil {
		return nil, errors.New("egress: an SSH bridge needs a host key check")
	}
	exe, err := os.Executable()
	if err != nil {
		return nil, err
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	b := make([]byte, 18)
	if _, err := rand.Read(b); err != nil {
		_ = ln.Close()
		return nil, err
	}
	br := &SSHBridge{d: d, target: target, hostKey: hostKey, ln: ln, token: base64.RawURLEncoding.EncodeToString(b), conns: map[io.Closer]bool{}}
	if signer != nil {
		br.auth = []ssh.AuthMethod{ssh.PublicKeys(signer)}
	}
	br.Command = shellQuote(exe) + " " + PipeArg + " " + ln.Addr().String() + " " + br.token
	br.wg.Add(1)
	go br.serve()
	return br, nil
}

func shellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// Close stops the bridge and its sessions.
func (b *SSHBridge) Close() error {
	err := b.ln.Close()
	b.mu.Lock()
	for c := range b.conns {
		_ = c.Close()
	}
	b.mu.Unlock()
	b.wg.Wait()
	return err
}

// Denied lists the dials the policy refused.
func (b *SSHBridge) Denied() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]string(nil), b.denied...)
}

func (b *SSHBridge) track(c io.Closer, on bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if on {
		b.conns[c] = true
	} else {
		delete(b.conns, c)
	}
}

func (b *SSHBridge) serve() {
	defer b.wg.Done()
	for {
		c, err := b.ln.Accept()
		if err != nil {
			return
		}
		b.wg.Add(1)
		go func() {
			defer b.wg.Done()
			b.track(c, true)
			defer b.track(c, false)
			defer func() { _ = c.Close() }()
			if err := b.handle(c); err != nil {
				_, _ = io.WriteString(c, "error: "+strings.ReplaceAll(err.Error(), "\n", " ")+"\n")
			}
		}()
	}
}

// parseSSHArgs reads OpenSSH-style arguments (git's ssh.variant=ssh): options, the
// destination, then the command.
func parseSSHArgs(args []string) (user, host string, port int, command string, err error) {
	port = 22
	i := 0
	for ; i < len(args) && strings.HasPrefix(args[i], "-"); i++ {
		switch a := args[i]; a {
		case "-p", "-o", "-l":
			if i+1 >= len(args) {
				return "", "", 0, "", fmt.Errorf("ssh option %s without a value", a)
			}
			i++
			switch a {
			case "-p":
				if port, err = strconv.Atoi(args[i]); err != nil { // #nosec G602 -- i < len(args): checked above
					return "", "", 0, "", fmt.Errorf("bad port %q", args[i]) // #nosec G602 -- as above
				}
			case "-l":
				user = args[i] // #nosec G602 -- as above
			}
		case "-4", "-6", "-T":
		case "-G":
			return "", "", 0, "", errors.New("ssh -G is not supported")
		default:
			return "", "", 0, "", fmt.Errorf("unsupported ssh option %s", a)
		}
	}
	if len(args)-i < 2 {
		return "", "", 0, "", errors.New("ssh: no destination and command")
	}
	host = args[i]
	if u, h, ok := strings.Cut(host, "@"); ok {
		user, host = u, h
	}
	return user, host, port, strings.Join(args[i+1:], " "), nil
}

func (b *SSHBridge) handle(c net.Conn) error {
	_ = c.SetReadDeadline(time.Now().Add(10 * time.Second))
	br := bufio.NewReader(c)
	line, err := br.ReadBytes('\n')
	if err != nil {
		return err
	}
	var req pipeRequest
	if err := json.Unmarshal(line, &req); err != nil || req.Token != b.token {
		return errors.New("not this bridge's pipe")
	}
	_ = c.SetReadDeadline(time.Time{})
	user, host, port, command, err := parseSSHArgs(req.Args)
	if err != nil {
		return err
	}
	if user == "" {
		user = b.target.User
	}
	t := b.target
	if !strings.EqualFold(host, t.Host) || port != t.Port || user != t.User {
		return fmt.Errorf("git asked for %s@%s:%d, not the mirror's remote", user, host, port)
	}
	verb, path, ok := strings.Cut(command, " ")
	if !ok || (verb != "git-upload-pack" && verb != "git-receive-pack") || path != "'"+t.Path+"'" {
		return fmt.Errorf("git asked to run %q, not the mirror's repo", command)
	}
	if !b.d.Policy.sshPortOK(port) {
		return b.refuse(fmt.Errorf("%w: port %d", ErrDenied, port))
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	raw, err := b.d.DialContext(ctx, net.JoinHostPort(host, strconv.Itoa(port)))
	if err != nil {
		if errors.Is(err, ErrDenied) {
			return b.refuse(err)
		}
		return err
	}
	b.track(raw, true)
	defer b.track(raw, false)
	sc, chans, reqs, err := ssh.NewClientConn(raw, net.JoinHostPort(host, strconv.Itoa(port)), &ssh.ClientConfig{
		User: user, Auth: b.auth, HostKeyCallback: b.hostKey, Timeout: 30 * time.Second})
	if err != nil {
		_ = raw.Close()
		return fmt.Errorf("ssh to %s: %w", host, err)
	}
	cl := ssh.NewClient(sc, chans, reqs)
	defer func() { _ = cl.Close() }()
	s, err := cl.NewSession()
	if err != nil {
		return err
	}
	defer func() { _ = s.Close() }()
	if req.Protocol != "" {
		_ = s.Setenv("GIT_PROTOCOL", req.Protocol) // servers may refuse; v0 then
	}
	stdin, err := s.StdinPipe()
	if err != nil {
		return err
	}
	stdout, err := s.StdoutPipe()
	if err != nil {
		return err
	}
	s.Stderr = io.Discard // git reads errors from the protocol stream
	if err := s.Start(command); err != nil {
		return err
	}
	if _, err := io.WriteString(c, "ok\n"); err != nil {
		return err
	}
	go func() {
		_, _ = io.Copy(stdin, br)
		_ = stdin.Close()
	}()
	_, _ = io.Copy(c, stdout)
	_ = s.Wait()
	return nil
}

func (b *SSHBridge) refuse(err error) error {
	b.mu.Lock()
	b.denied = append(b.denied, err.Error())
	b.mu.Unlock()
	return err
}

func (p Policy) sshPortOK(port int) bool {
	if port == 22 {
		return true
	}
	for _, q := range p.Ports {
		if q == port {
			return true
		}
	}
	return false
}
