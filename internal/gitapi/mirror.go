package gitapi

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	gitv1 "github.com/hyperspike/gitdb/api/gen/gitdb/git/v1"
	"github.com/hyperspike/gitdb/internal/egress"
	nodev1 "github.com/hyperspike/gitdb/internal/gen/gitdb/node/v1"
	"github.com/hyperspike/gitdb/internal/gitexec"
	"github.com/hyperspike/gitdb/internal/keys"
	"github.com/hyperspike/gitdb/internal/transport"
)

// Mirrors (M6.X1). Both directions work in a scratch bare repo whose objects borrow the
// replica's through an alternate, so the replica never changes and its lock is held only to
// read its refs:
//
//   - Fetch fetches into the scratch repo, compares what it got with the replica's refs
//     under the refspecs' local sides, and answers with those ref changes and the objects
//     they need that the replica lacks; the router lands them through the push path.
//   - Push writes the replica's pinned refs into the scratch repo and pushes from there.
//
// git dials out only through an egress.Proxy, which checks every resolved address against
// the policy; protocol.allow keeps it to http(s), and the credential travels in config set
// through the environment, never in arguments, URLs or errors.

// maxRefspecs caps a mirror call's refspecs; maxMirrorChanges caps a fetch's ref changes.
const (
	maxRefspecs      = 32
	maxMirrorChanges = 100000
	// maxMirrorResult keeps the changes inside one gRPC message (4 MiB by default), here and
	// in the public response: about 20,000 refs.
	maxMirrorResult = 3 << 20
)

var defaultRefspecs = []string{"+refs/heads/*:refs/heads/*", "+refs/tags/*:refs/tags/*"}

// refspec is a checked "[+]src:dst".
type refspec struct {
	force    bool
	src, dst string
}

func parseRefspecs(in []string) ([]refspec, error) {
	if len(in) == 0 {
		in = defaultRefspecs
	}
	if len(in) > maxRefspecs {
		return nil, invalid("at most %d refspecs", maxRefspecs)
	}
	var out []refspec
	for _, s := range in {
		var rs refspec
		body := s
		if strings.HasPrefix(body, "+") {
			rs.force, body = true, body[1:]
		}
		src, dst, ok := strings.Cut(body, ":")
		if !ok {
			return nil, invalid("refspec %q is not [+]<src>:<dst>", s)
		}
		for _, side := range []string{src, dst} {
			if !strings.HasPrefix(side, "refs/") || strings.Count(side, "*") > 1 || strings.ContainsAny(side, " \t\n\\^~:?[") ||
				strings.Contains(side, "..") || strings.Contains(side, "//") || strings.HasSuffix(side, "/") {
				return nil, invalid("refspec %q: each side is a full ref name with at most one *", s)
			}
		}
		if strings.Contains(src, "*") != strings.Contains(dst, "*") {
			return nil, invalid("refspec %q: a * on one side needs one on the other", s)
		}
		rs.src, rs.dst = src, dst
		out = append(out, rs)
	}
	return out, nil
}

// match says whether name matches pattern (a ref name with at most one *).
func match(pattern, name string) bool {
	pre, suf, glob := strings.Cut(pattern, "*")
	if !glob {
		return name == pattern
	}
	return len(name) > len(pre)+len(suf) && strings.HasPrefix(name, pre) && strings.HasSuffix(name, suf)
}

func (rs refspec) git() string {
	s := rs.src + ":" + rs.dst
	if rs.force {
		s = "+" + s
	}
	return s
}

// remote is a checked mirror remote: the URL git gets, and for SSH the one target the
// bridge may reach.
type remote struct {
	url string
	ssh *egress.SSHTarget
}

// scpLike is git's [user@]host:path SSH syntax.
var scpLike = regexp.MustCompile(`^(?:([A-Za-z0-9._-]+)@)?([A-Za-z0-9.-]+):([^/][^:]*|/[^:]*)$`)

// sshPath is what an SSH path may hold: no quotes, spaces or shell characters.
var sshPath = regexp.MustCompile(`^/?[A-Za-z0-9._~/-]+$`)

// mirrorRemote checks a remote's URL against the policy's schemes.
func (s *Server) mirrorRemote(rem *gitv1.MirrorRemote) (remote, error) {
	if rem == nil || rem.GetUrl() == "" {
		return remote{}, invalid("remote.url is required")
	}
	raw := rem.GetUrl()
	if strings.ContainsAny(raw, " \n\t\r'\"\\") {
		return remote{}, invalid("remote.url is not a plain URL")
	}
	if !strings.Contains(raw, "://") {
		m := scpLike.FindStringSubmatch(raw)
		if m == nil {
			return remote{}, invalid("remote.url must be https:// or ssh://")
		}
		return s.sshRemote(raw, m[1], m[2], 22, m[3])
	}
	u, err := url.Parse(raw)
	switch {
	case err != nil:
		return remote{}, invalid("remote.url: %v", err)
	case u.Host == "" || u.Opaque != "" || u.Fragment != "" || u.RawQuery != "" && u.Scheme == "ssh":
		return remote{}, invalid("remote.url has no host, or more than a URL")
	case u.Scheme == "ssh":
		if _, hasPass := u.User.Password(); hasPass {
			return remote{}, invalid("remote.url can't carry a password: pass a credential")
		}
		port := 22
		if ps := u.Port(); ps != "" {
			if port, err = strconv.Atoi(ps); err != nil {
				return remote{}, invalid("remote.url: bad port")
			}
		}
		return s.sshRemote(raw, u.User.Username(), u.Hostname(), port, u.Path)
	case u.User != nil:
		return remote{}, invalid("remote.url can't carry a user or password: pass a credential")
	case u.Scheme == "https":
	case u.Scheme == "http" && s.cfg.Egress.AllowHTTP:
	case u.Scheme == "http":
		return remote{}, status.Error(codes.PermissionDenied, "plain http:// remotes are not allowed here")
	default:
		return remote{}, invalid("remote.url must be https:// or ssh://")
	}
	return remote{url: raw}, nil
}

func (s *Server) sshRemote(raw, user, host string, port int, path string) (remote, error) {
	if !sshPath.MatchString(path) || strings.Contains(path, "..") {
		return remote{}, invalid("remote.url's path has characters an SSH remote can't take")
	}
	if strings.HasPrefix(host, "-") || strings.HasPrefix(user, "-") {
		return remote{}, invalid("remote.url's host or user starts with -")
	}
	if user == "" {
		user = "git"
	}
	return remote{url: raw, ssh: &egress.SSHTarget{Host: host, Port: port, User: user, Path: path}}, nil
}

// mirrorGit is one mirror call's way out: the proxy (https) or the bridge (ssh), and the git
// config that uses it.
type mirrorGit struct {
	s      *Server
	url    string
	proxy  *egress.Proxy
	bridge *egress.SSHBridge
	config [][2]string
	quota  *egress.Quota // nil: no bound on what the remote sends
}

// credential reads a mirror credential's secret, checking the reference.
func (s *Server) credential(ctx context.Context, c *gitv1.MirrorCredential) (string, error) {
	if s.cfg.Secrets == nil {
		return "", precondition("this node has no mirror_secrets to read credentials from")
	}
	if _, _, err := keys.SplitSecretRef(c.GetSecretRef()); err != nil {
		return "", invalid("credential.secret_ref is not <path>#<field>")
	}
	if p := s.cfg.SecretPrefix; p != "" && !strings.HasPrefix(c.GetSecretRef(), strings.TrimSuffix(p, "/")+"/") {
		return "", status.Errorf(codes.PermissionDenied, "credential.secret_ref must be under %s/", strings.TrimSuffix(p, "/"))
	}
	secret, err := s.cfg.Secrets.Read(ctx, c.GetSecretRef())
	switch {
	case errors.Is(err, keys.ErrNoSecret):
		return "", precondition("credential.secret_ref names no secret")
	case err != nil:
		s.cfg.Log.WarnContext(ctx, "mirror: reading a credential", "err", err)
		return "", status.Error(codes.Unavailable, "the mirror credential can't be read; retry")
	}
	return secret, nil
}

// mirrorGit sets up a way out to rem; limit bounds what it may send, 0 for no bound.
func (s *Server) mirrorGit(ctx context.Context, rem *gitv1.MirrorRemote, limit int64) (*mirrorGit, error) {
	r, err := s.mirrorRemote(rem)
	if err != nil {
		return nil, err
	}
	m := &mirrorGit{s: s, url: r.url}
	if limit > 0 {
		m.quota = &egress.Quota{Max: limit}
	}
	cfg := [][2]string{
		{"protocol.allow", "never"},
		{"http.followRedirects", "false"},
		{"credential.helper", ""},
		{"core.askPass", ""},
		{"submodule.recurse", "false"},
		{"fetch.recurseSubmodules", "false"},
		{"gc.auto", "0"},
	}
	if r.ssh != nil {
		return m.startSSH(ctx, rem, *r.ssh, cfg)
	}
	cfg = append(cfg, [2]string{"protocol.https.allow", "always"}, [2]string{"http.proxyAuthMethod", "basic"})
	if s.cfg.Egress.AllowHTTP {
		cfg = append(cfg, [2]string{"protocol.http.allow", "always"})
	}
	if c := rem.GetCredential(); c != nil {
		secret, err := s.credential(ctx, c)
		if err != nil {
			return nil, err
		}
		user := c.GetUsername()
		if user == "" {
			user = "git"
		}
		if strings.ContainsAny(user, ":\n\r") || strings.ContainsAny(secret, "\n\r") {
			return nil, invalid("credential.username can't contain ':' or newlines")
		}
		cfg = append(cfg, [2]string{"http.extraHeader", "Authorization: Basic " + base64.StdEncoding.EncodeToString([]byte(user+":"+secret))})
	}
	p, err := egress.Start(egress.Dialer{Policy: s.cfg.Egress, Quota: m.quota})
	if err != nil {
		return nil, err
	}
	m.proxy = p
	m.config = append(cfg, [2]string{"http.proxy", p.URL})
	return m, nil
}

// startSSH sets m up for an SSH remote: the key from the credential (a private key in
// OpenSSH or PEM form), the host keys from the request, and the bridge.
func (m *mirrorGit) startSSH(ctx context.Context, rem *gitv1.MirrorRemote, t egress.SSHTarget, cfg [][2]string) (*mirrorGit, error) {
	s := m.s
	if len(rem.GetKnownHosts()) == 0 {
		return nil, invalid("an ssh remote needs known_hosts: its host keys")
	}
	hostKey, err := knownHosts(rem.GetKnownHosts())
	if err != nil {
		return nil, err
	}
	var signer ssh.Signer
	if c := rem.GetCredential(); c != nil {
		if c.GetUsername() != "" && c.GetUsername() != t.User {
			if strings.Contains(m.url, "@") {
				return nil, invalid("credential.username and remote.url's user differ")
			}
			t.User = c.GetUsername()
		}
		secret, err := s.credential(ctx, c)
		if err != nil {
			return nil, err
		}
		if signer, err = ssh.ParsePrivateKey([]byte(secret)); err != nil {
			return nil, precondition("credential.secret_ref isn't an unencrypted SSH private key")
		}
	}
	b, err := egress.StartSSHBridge(egress.Dialer{Policy: s.cfg.Egress, Quota: m.quota}, t, signer, hostKey)
	if err != nil {
		return nil, err
	}
	m.bridge = b
	m.config = append(cfg, [2]string{"protocol.ssh.allow", "always"}, [2]string{"core.sshCommand", b.Command}, [2]string{"ssh.variant", "ssh"})
	if t.User != "git" && !strings.Contains(m.url, "@") {
		// The username came from the credential: put it in the URL git uses.
		if strings.HasPrefix(m.url, "ssh://") {
			m.url = "ssh://" + t.User + "@" + strings.TrimPrefix(m.url, "ssh://")
		} else {
			m.url = t.User + "@" + m.url
		}
	}
	return m, nil
}

// knownHosts checks host keys against lines in known_hosts form ("host key-type base64",
// "[host]:port ..." off port 22, hashed entries too).
func knownHosts(lines []string) (ssh.HostKeyCallback, error) {
	f, err := os.CreateTemp("", "gitdb-known-hosts-")
	if err != nil {
		return nil, err
	}
	defer func() { _ = os.Remove(f.Name()) }()
	for _, l := range lines {
		if strings.ContainsAny(l, "\n\r") {
			return nil, invalid("a known_hosts entry is one line")
		}
		if _, _, _, _, _, err := ssh.ParseKnownHosts([]byte(l)); err != nil {
			return nil, invalid("known_hosts entry %q: %v", l, err)
		}
		if _, err := f.WriteString(l + "\n"); err != nil {
			_ = f.Close()
			return nil, err
		}
	}
	if err := f.Close(); err != nil {
		return nil, err
	}
	return knownhosts.New(f.Name())
}

func (m *mirrorGit) close() {
	if m.proxy != nil {
		_ = m.proxy.Close()
	}
	if m.bridge != nil {
		_ = m.bridge.Close()
	}
}

func (m *mirrorGit) denied() []string {
	if m.proxy != nil {
		return m.proxy.Denied()
	}
	return m.bridge.Denied()
}

// run runs a networked git command in dir and maps its failure.
func (m *mirrorGit) run(ctx context.Context, dir string, args ...string) ([]byte, error) {
	var out bytes.Buffer
	err := m.s.cfg.Git.Run(ctx, gitexec.Cmd{Dir: dir, Class: gitexec.Bulk, Config: m.config, Stdout: &out, Args: args})
	if err == nil {
		return out.Bytes(), nil
	}
	if d := m.denied(); len(d) > 0 {
		return out.Bytes(), status.Errorf(codes.PermissionDenied, "the egress policy refused the remote: %s", d[0])
	}
	if ctx.Err() != nil {
		return out.Bytes(), ctx.Err()
	}
	if m.quota != nil && m.quota.Exceeded() {
		return out.Bytes(), status.Errorf(codes.ResourceExhausted, "the remote has more than %d bytes to send (mirror_max_input_size)", m.quota.Max)
	}
	var ge *gitexec.Error
	if errors.As(err, &ge) && ge.ExitCode > 0 {
		msg := strings.TrimSpace(ge.Stderr)
		if i := strings.LastIndex(msg, "fatal: "); i >= 0 {
			msg = msg[i:]
		}
		if len(msg) > 512 {
			msg = msg[:512]
		}
		return out.Bytes(), &remoteError{msg: msg}
	}
	return out.Bytes(), err
}

// remoteError is git failing against the remote; push still has its porcelain output.
type remoteError struct{ msg string }

func (e *remoteError) Error() string { return "remote: " + e.msg }

func remoteStatus(err error) error {
	var re *remoteError
	if errors.As(err, &re) {
		return status.Error(codes.FailedPrecondition, re.Error())
	}
	return err
}

// scratch makes a bare repo under the work that borrows the replica's objects.
func (w *work) scratch(ctx context.Context) (string, error) {
	dir := filepath.Join(w.tmp, "mirror.git")
	if err := w.s.cfg.Git.Run(ctx, gitexec.Cmd{Args: []string{"init", "--bare", "-q", "--object-format=" + w.r.format, dir}}); err != nil {
		return "", err
	}
	alt := filepath.Join(dir, "objects", "info", "alternates")
	if err := os.WriteFile(alt, []byte(filepath.Join(w.r.dir, "objects")+"\n"), 0o600); err != nil {
		return "", err
	}
	return dir, nil
}

// refsUnder lists dir's refs matching any of patterns, by name.
func (s *Server) refsUnder(ctx context.Context, dir string, env []string, patterns []string) (map[string]string, error) {
	args := []string{"for-each-ref", "--format=%(objectname) %(refname)"}
	for _, p := range patterns {
		pre, _, _ := strings.Cut(p, "*")
		args = append(args, pre)
	}
	out, err := s.cfg.Git.Output(ctx, gitexec.Cmd{Dir: dir, Env: env, Class: gitexec.Read, Args: args})
	if err != nil {
		return nil, err
	}
	refs := map[string]string{}
	sc := bufio.NewScanner(bytes.NewReader(out))
	sc.Buffer(nil, 1<<20)
	for sc.Scan() {
		id, name, ok := strings.Cut(sc.Text(), " ")
		if !ok {
			continue
		}
		for _, p := range patterns {
			if match(p, name) {
				refs[name] = id
				break
			}
		}
	}
	return refs, sc.Err()
}

// mirrorFetch fetches into a scratch repo and answers with the ref changes.
func (o *op) mirrorFetch(ctx context.Context, gen transport.Generation, req *gitv1.FetchMirrorRequest) (*nodev1.ComputeResult, error) {
	specs, err := parseRefspecs(req.GetRefspecs())
	if err != nil {
		return nil, err
	}
	var limit int64
	if req.GetImportHistory() {
		limit = o.s.cfg.MirrorMaxInputSize
	}
	m, err := o.s.mirrorGit(ctx, req.GetRemote(), limit)
	if err != nil {
		return nil, err
	}
	defer m.close()
	var dsts []string
	for _, rs := range specs {
		dsts = append(dsts, rs.dst)
	}
	var local map[string]string
	err = o.s.cfg.Repos.Pin(ctx, o.r.id, gen, func(dir string, g transport.Generation) error {
		o.r.dir, o.r.gen = dir, g
		local, err = o.s.refsUnder(ctx, dir, nil, dsts)
		return err
	})
	if err != nil {
		return nil, err
	}
	w, err := o.s.newWork(o.r)
	if err != nil {
		return nil, err
	}
	o.w = w
	sc, err := w.scratch(ctx)
	if err != nil {
		return nil, err
	}
	args := []string{"fetch", "--no-tags", "--no-write-fetch-head", "--no-auto-gc", "--no-recurse-submodules", "--quiet", "--", m.url}
	for _, rs := range specs {
		args = append(args, rs.git())
	}
	if _, err := m.run(ctx, sc, args...); err != nil {
		return nil, remoteStatus(err)
	}
	fetched, err := o.s.refsUnder(ctx, sc, nil, dsts)
	if err != nil {
		return nil, err
	}
	res := &nodev1.ComputeResult{}
	spec := func(name string) refspec {
		for _, rs := range specs {
			if match(rs.dst, name) {
				return rs
			}
		}
		return refspec{}
	}
	names := make([]string, 0, len(fetched))
	for n := range fetched {
		names = append(names, n)
	}
	slices.Sort(names)
	var tips []string
	for _, name := range names {
		nw, old := fetched[name], local[name]
		if nw == old {
			continue
		}
		if old != "" && !spec(name).force {
			ff, err := w.isAncestor(ctx, sc, old, nw)
			if err != nil {
				return nil, err
			}
			if !ff {
				res.Rejected = append(res.Rejected, &gitv1.MirrorRefStatus{Name: name, Status: gitv1.MirrorRefStatus_STATUS_REJECTED, Reason: "non-fast-forward"})
				continue
			}
		}
		res.Changes = append(res.Changes, &gitv1.RefChange{Name: name, OldTarget: old, NewTarget: nw})
		tips = append(tips, nw)
	}
	if req.GetPrune() {
		var gone []string
		for name := range local {
			if _, ok := fetched[name]; !ok {
				gone = append(gone, name)
			}
		}
		slices.Sort(gone)
		for _, name := range gone {
			res.Changes = append(res.Changes, &gitv1.RefChange{Name: name, OldTarget: local[name]})
		}
	}
	if len(res.Changes) > maxMirrorChanges {
		return nil, precondition("the fetch changes %d refs, over %d: narrow the refspecs", len(res.Changes), maxMirrorChanges)
	}
	if n := proto.Size(res); n > maxMirrorResult {
		return nil, precondition("the fetch changes %d refs, too many for one call: narrow the refspecs", len(res.Changes))
	}
	if len(tips) > 0 {
		// The objects the new targets need that the replica's refs don't reach.
		out, err := o.s.cfg.Git.Output(ctx, gitexec.Cmd{Dir: sc, Class: gitexec.Bulk,
			Stdin: strings.NewReader(strings.Join(tips, "\n") + "\n"),
			Args:  []string{"rev-list", "--objects", "--no-object-names", "--stdin", "--not", "--alternate-refs"}})
		if err != nil {
			return nil, err
		}
		w.copied = strings.Fields(string(out))
		w.q.Alternates = append(w.q.Alternates, filepath.Join(sc, "objects"))
	}
	return res, nil
}

// isAncestor says whether a is an ancestor of b in dir; false when either isn't a commit.
func (w *work) isAncestor(ctx context.Context, dir, a, b string) (bool, error) {
	err := w.s.cfg.Git.Run(ctx, gitexec.Cmd{Dir: dir, Class: gitexec.Read, Args: []string{"merge-base", "--is-ancestor", a, b}})
	var ge *gitexec.Error
	switch {
	case err == nil:
		return true, nil
	case errors.As(err, &ge) && ge.ExitCode == 1:
		return false, nil
	case errors.As(err, &ge) && ge.ExitCode == 128:
		return false, nil // a tag or tree: not a fast-forward
	}
	return false, err
}

// mirrorPush pushes the replica's pinned refs from a scratch repo.
func (o *op) mirrorPush(ctx context.Context, gen transport.Generation, req *gitv1.PushMirrorRequest) (*nodev1.ComputeResult, error) {
	specs, err := parseRefspecs(req.GetRefspecs())
	if err != nil {
		return nil, err
	}
	m, err := o.s.mirrorGit(ctx, req.GetRemote(), 0)
	if err != nil {
		return nil, err
	}
	defer m.close()
	var srcs []string
	for _, rs := range specs {
		srcs = append(srcs, rs.src)
	}
	var local map[string]string
	err = o.s.cfg.Repos.Pin(ctx, o.r.id, gen, func(dir string, g transport.Generation) error {
		o.r.dir, o.r.gen = dir, g
		local, err = o.s.refsUnder(ctx, dir, nil, srcs)
		return err
	})
	if err != nil {
		return nil, err
	}
	w, err := o.s.newWork(o.r)
	if err != nil {
		return nil, err
	}
	o.w = w
	sc, err := w.scratch(ctx)
	if err != nil {
		return nil, err
	}
	var in strings.Builder
	for name, id := range local {
		fmt.Fprintf(&in, "create %s %s\n", name, id)
	}
	if in.Len() > 0 {
		if err := o.s.cfg.Git.Run(ctx, gitexec.Cmd{Dir: sc, Class: gitexec.Control, Stdin: strings.NewReader(in.String()),
			Args: []string{"update-ref", "--stdin"}}); err != nil {
			return nil, err
		}
	}
	args := []string{"push", "--porcelain", "--no-recurse-submodules", "--no-verify"}
	if req.GetPrune() {
		args = append(args, "--prune")
	}
	args = append(args, "--", m.url)
	for _, rs := range specs {
		args = append(args, rs.git())
	}
	out, err := m.run(ctx, sc, args...)
	updates := parsePushPorcelain(out)
	if err != nil {
		var re *remoteError
		if !errors.As(err, &re) || len(updates) == 0 {
			return nil, remoteStatus(err)
		}
		// Some refs were rejected: that's in updates.
	}
	return &nodev1.ComputeResult{Pushed: updates}, nil
}

// parsePushPorcelain reads git push --porcelain: "<flag>\t<from>:<to>\t<summary>".
func parsePushPorcelain(out []byte) []*gitv1.MirrorRefStatus {
	var ups []*gitv1.MirrorRefStatus
	for line := range strings.SplitSeq(string(out), "\n") {
		f := strings.SplitN(line, "\t", 3)
		if len(f) < 2 || len(f[0]) != 1 {
			continue
		}
		_, to, ok := strings.Cut(f[1], ":")
		if !ok {
			continue
		}
		u := &gitv1.MirrorRefStatus{Name: to}
		summary := ""
		if len(f) == 3 {
			summary = f[2]
		}
		switch f[0] {
		case " ":
			u.Status = gitv1.MirrorRefStatus_STATUS_UPDATED
		case "+":
			u.Status = gitv1.MirrorRefStatus_STATUS_FORCED
		case "*":
			u.Status = gitv1.MirrorRefStatus_STATUS_CREATED
		case "-":
			u.Status = gitv1.MirrorRefStatus_STATUS_DELETED
		case "=":
			u.Status = gitv1.MirrorRefStatus_STATUS_UP_TO_DATE
		case "!":
			u.Status = gitv1.MirrorRefStatus_STATUS_REJECTED
			u.Reason = summary
			if i := strings.Index(summary, "("); i >= 0 && strings.HasSuffix(summary, ")") {
				u.Reason = summary[i+1 : len(summary)-1]
			}
		default:
			continue
		}
		ups = append(ups, u)
	}
	return ups
}
