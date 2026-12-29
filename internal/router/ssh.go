package router

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/hyperspike/gitdb/internal/auth"
	"github.com/hyperspike/gitdb/internal/authzprovider"
	"github.com/hyperspike/gitdb/internal/pktline"
	"github.com/hyperspike/gitdb/internal/sshserver"
	"github.com/hyperspike/gitdb/internal/telemetry"
	"github.com/hyperspike/gitdb/internal/transport"
)

// Exit statuses of an SSH command. git prints the server's stderr and then fails on any
// non-zero status; 128 is what git itself uses for fatal errors.
const (
	exitOK    = 0
	exitFatal = 128
	// ExitDrop asks the SSH server to drop the connection without an exit status: a crash
	// failpoint fired (F4–F7), and the client must see the connection die.
	ExitDrop = -1
)

// msgNotFound answers both a missing repo and one the caller can't read, so neither leaks.
const msgNotFound = "gitdb: repository not found\n"

// maxV2Request bounds one protocol v2 command read from an SSH client. A fetch request's
// haves are sent in rounds, so this is far above what git sends in one.
const maxV2Request = 64 << 20

// ServeSSH runs git-upload-pack or git-receive-pack for an SSH session (M3.S1, M3.S2). Access
// is checked once, when the command starts (design §11.4); a push is checked again at commit.
// rw is the channel and stays open after the command, so nothing here reads it to EOF unless
// git closes its side, as it does after sending a pack.
func (r *Router) ServeSSH(ctx context.Context, service, rawPath, gitProtocol string, p *auth.Principal,
	rw io.ReadWriter, stderr io.Writer) (status int) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer func() {
		// crashAt stands for this router dying by panicking with http.ErrAbortHandler, which
		// net/http turns into a dropped connection. Do the same here.
		if v := recover(); v != nil {
			if err, ok := v.(error); ok && errors.Is(err, http.ErrAbortHandler) {
				status = ExitDrop
				return
			}
			panic(v)
		}
	}()
	fatal := func(msg string) int {
		_, _ = io.WriteString(stderr, msg)
		return exitFatal
	}
	need := auth.Read
	if service == "git-receive-pack" {
		need = auth.Write
	}
	ctx, repo, role, refused := r.sshAdmit(ctx, rawPath, p, need, strings.TrimPrefix(service, "git-"), gitProtocol)
	if refused != "" {
		return fatal(refused)
	}

	if service == "git-receive-pack" {
		return r.sshReceivePack(ctx, repo, p, role, gitProtocol, rw, stderr)
	}
	var err error
	if strings.Contains(gitProtocol, "version=2") {
		err = r.sshUploadPackV2(ctx, repo, gitProtocol, rw)
	} else {
		var in io.Reader = rw
		var gate *v0Gate
		if counted(ctx) {
			gate = newV0Gate(rw, func(q sniffed) error { return r.countExchange(ctx, svcUploadPack, q.kind(), q, false) })
			in = gate
			ctx = context.WithValue(ctx, gateKey{}, gate)
		}
		_, err = r.uploadPackAny(ctx, repo, transport.UploadPackHeader{GitProtocol: gitProtocol, Stateful: true}, in, rw)
		if gerr := gate.result(); gerr != nil {
			err = gerr
		}
	}
	var rejected *exchangeRefused
	switch {
	case err == nil:
		return exitOK
	case errors.As(err, &rejected):
		return fatal(rejected.msg + "\n")
	case errors.Is(err, ErrAuthzUnavailable):
		r.cfg.Log.WarnContext(ctx, "ssh: count an exchange", "err", err)
		return fatal(msgAuthzRetry + "\n")
	case errors.Is(err, errNoReplica), errors.Is(err, transport.ErrUnavailable):
		return fatal("gitdb: no replica available, retry\n")
	default:
		r.cfg.Log.WarnContext(ctx, "ssh: upload-pack", "err", err)
		return fatal("gitdb: upload-pack failed\n")
	}
}

// sshAdmit resolves an SSH command's repo and checks p's role on it. refused, when not empty, is
// what to tell the client instead of going on. A refusal of service (upload-pack or
// receive-pack; "" for none) is recorded (M5.E2).
func (r *Router) sshAdmit(ctx context.Context, rawPath string, p *auth.Principal, need auth.Role, service, gitProtocol string) (_ context.Context, repo Repo, role auth.Role, refused string) {
	deny := func(repo *Repo, path, reason, detail string) {
		if service != "" {
			r.refused(ctx, viaSSH, service, p, repo, path, gitProtocol, reason, detail)
		}
	}
	repoPath, ok := normalizeRepoPath(strings.TrimPrefix(rawPath, "~"))
	if !ok {
		deny(nil, rawPath, reasonNotFound, "malformed path")
		return ctx, repo, role, msgNotFound
	}
	repo, err := r.cfg.Store.ResolveRepo(ctx, repoPath)
	if errors.Is(err, ErrNotFound) {
		deny(nil, repoPath, reasonNotFound, "no such repository")
		return ctx, repo, role, msgNotFound
	}
	if err != nil {
		r.cfg.Log.ErrorContext(ctx, "ssh: resolve repo", "err", err)
		return ctx, repo, role, internalMsg(err)
	}
	ctx = withCaller(telemetry.WithRepoID(ctx, int64(repo.ID)), viaSSH, p)
	role, count, err := r.roleCounted(ctx, repo, p)
	ctx = withCounting(ctx, count, repo, p, viaSSH, gitProtocol)
	if errors.Is(err, ErrAuthzUnavailable) {
		r.cfg.Log.WarnContext(ctx, "ssh: authorize", "err", err)
		return ctx, repo, role, msgAuthzRetry + "\n"
	}
	if err != nil {
		r.cfg.Log.ErrorContext(ctx, "ssh: authorize", "err", err)
		return ctx, repo, role, internalMsg(err)
	}
	switch {
	case role < auth.Read:
		deny(&repo, "", reasonNotFound, "no read access")
		return ctx, repo, role, msgNotFound
	case role < need:
		deny(&repo, "", reasonForbidden, "permission denied")
		return ctx, repo, role, "gitdb: permission denied\n"
	case repo.Tier != "hot":
		return ctx, repo, role, "gitdb: repository is archived; rehydration arrives with archiving\n"
	}
	return ctx, repo, role, ""
}

// ServeLFSAuthenticate runs git-lfs-authenticate for an SSH session: the forge's LFS address and
// a credential for it, which Git LFS then uses over HTTPS. gitdb has no LFS of its own, so
// without a forge that does, there is no such command.
func (r *Router) ServeLFSAuthenticate(ctx context.Context, rawPath, operation string, p *auth.Principal, stdout, stderr io.Writer) int {
	fatal := func(msg string) int {
		_, _ = io.WriteString(stderr, msg)
		return exitFatal
	}
	none := func() int {
		sshserver.NoCommand(stderr, sshserver.LFSAuthenticate)
		return sshserver.ExitNoCommand
	}
	if r.cfg.Provider == nil {
		return none()
	}
	need, op := auth.Read, authzprovider.Read
	if operation == "upload" {
		need, op = auth.Write, authzprovider.Write
	}
	ctx, repo, _, refused := r.sshAdmit(ctx, rawPath, p, need, "", "")
	if refused != "" {
		return fatal(refused)
	}
	a, err := r.cfg.Provider.LFSAuthenticate(ctx, providerRequest(ctx, repo, p, op, ""))
	switch {
	case errors.Is(err, authzprovider.ErrNoLFS):
		return none()
	case errors.Is(err, authzprovider.ErrDenied):
		return fatal("gitdb: permission denied\n")
	case err != nil:
		return fatal(msgAuthzRetry + "\n")
	}
	if err := json.NewEncoder(stdout).Encode(struct {
		Href      string            `json:"href"`
		Header    map[string]string `json:"header"`
		ExpiresIn int64             `json:"expires_in"`
	}{a.Href, a.Header, int64(a.ExpiresIn.Seconds())}); err != nil {
		return exitFatal
	}
	return exitOK
}

// sshUploadPackV2 serves protocol v2 as a series of stateless exchanges, one per command, all
// on the replica that served the capability advertisement and at its generation. Each fetch
// therefore goes through the same want check as over HTTP (F5), and the session's reads stay
// consistent with each other without a session token: the connection is the session.
func (r *Router) sshUploadPackV2(ctx context.Context, repo Repo, gitProtocol string, rw io.ReadWriter) error {
	if err := r.countExchange(ctx, svcUploadPack, kindAdvertise, sniffed{}, true); err != nil {
		return err
	}
	pin, err := r.uploadPackAny(ctx, repo, transport.UploadPackHeader{GitProtocol: gitProtocol, AdvertiseRefs: true}, nil, rw)
	if err != nil {
		return err
	}
	pr := pktline.NewReader(rw)
	for {
		req, err := readV2Request(pr)
		if errors.Is(err, io.EOF) {
			return nil // the client hung up between commands, as it does when done
		}
		if err != nil {
			return err
		}
		if req == nil {
			return nil // a bare flush: the client is done
		}
		if counted(ctx) {
			q := sniffRequest(req)
			if err := r.countExchange(ctx, svcUploadPack, q.kind(), q, true); err != nil {
				return err
			}
		}
		hdr := transport.UploadPackHeader{Repo: repo.ID, GitProtocol: gitProtocol, MinGeneration: pin.gen}
		op, in, out := r.beginRead(ctx, "fetch", repo, gitProtocol, bytes.NewReader(req), rw)
		err = r.uploadPackOn(op.ctx, pin.node, hdr, in, out)
		r.endRead(op, pin.node, pin.gen, err)
		if err != nil {
			return err
		}
	}
}

// readV2Request reads one v2 command, up to and including its closing flush, re-framed. It
// returns nil for a request that is only a flush.
func readV2Request(pr *pktline.Reader) ([]byte, error) {
	var buf bytes.Buffer
	w := pktline.NewWriter(&buf)
	for first := true; ; first = false {
		kind, p, err := pr.Read()
		if err != nil {
			if !first && errors.Is(err, io.EOF) {
				err = io.ErrUnexpectedEOF
			}
			return nil, err
		}
		switch kind {
		case pktline.Flush:
			if first {
				return nil, nil
			}
			_ = w.Flush()
			return buf.Bytes(), nil
		case pktline.Delim:
			_ = w.Delim()
		case pktline.Data:
			_ = w.Data(p)
		default:
			return nil, fmt.Errorf("%w: unexpected %s in a v2 request", errProtocol, kind)
		}
		if buf.Len() > maxV2Request {
			return nil, fmt.Errorf("%w: v2 request over %d bytes", errProtocol, maxV2Request)
		}
	}
}

// sshReceivePack is the push path over SSH: the advertisement from PostgreSQL, then the same
// write path as HTTPS (design §5.1).
func (r *Router) sshReceivePack(ctx context.Context, repo Repo, p *auth.Principal, role auth.Role, gitProtocol string, rw io.ReadWriter, stderr io.Writer) int {
	start := time.Now()
	pw := pktline.NewWriter(rw)
	// receive-pack has no v2; a client asking for v1 gets the version line first.
	if strings.Contains(gitProtocol, "version=1") {
		_ = pw.Line("version 1")
	}
	_, refs, err := r.cfg.Store.Refs(ctx, repo)
	if err != nil {
		r.cfg.Log.ErrorContext(ctx, "ssh advertise: read refs", "err", err)
		_, _ = io.WriteString(stderr, internalMsg(err))
		return exitFatal
	}
	if err := writeReceivePackAdvertisement(pw, refs, repo.ObjectFormat); err != nil {
		return exitFatal
	}
	req, err := readPushRequest(rw, repo.ObjectFormat)
	if errors.Is(err, io.EOF) || (err == nil && len(req.Commands) == 0) {
		return exitOK // nothing to push
	}
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "gitdb: %v\n", err)
		return exitFatal
	}
	if !allDeletes(req.Commands) {
		req.Pack = packEnd(ctx, req.Pack, hashLen(repo.ObjectFormat))
	}
	sideband := req.Caps.Has("side-band-64k")
	var prog *progress
	if sideband && !req.Caps.Has("quiet") {
		prog = &progress{w: pw}
	}
	res := r.push(ctx, repo, p, role, req, prog)
	r.pushed(ctx, viaSSH, repo, p, gitProtocol, start, res)
	// A client sends a pack when any of its commands isn't a delete; read the rest of it (to
	// the pack's end, as packEnd finds it: libgit2 keeps the channel open) so the client gets
	// the report instead of a broken pipe. With only deletes there is no pack.
	if !allDeletes(req.Commands) {
		_, _ = io.Copy(io.Discard, io.LimitReader(req.Pack, r.cfg.MaxPackInputSize+1))
	}
	if req.Caps.Has("report-status") {
		_ = writeReport(pw, sideband, res.unpack, res.cmds)
	}
	return exitOK
}
