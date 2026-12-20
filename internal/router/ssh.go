package router

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/hyperspike/gitdb/internal/auth"
	"github.com/hyperspike/gitdb/internal/pktline"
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
	repoPath, ok := normalizeRepoPath(strings.TrimPrefix(rawPath, "~"))
	if !ok {
		return fatal(msgNotFound)
	}
	repo, err := r.cfg.Store.ResolveRepo(ctx, repoPath)
	if errors.Is(err, ErrNotFound) {
		return fatal(msgNotFound)
	}
	if err != nil {
		r.cfg.Log.ErrorContext(ctx, "ssh: resolve repo", "err", err)
		return fatal(internalMsg(err))
	}
	ctx = withCaller(telemetry.WithRepoID(ctx, int64(repo.ID)), viaSSH, p)
	role, err := r.role(ctx, repo, p)
	if errors.Is(err, ErrAuthzUnavailable) {
		r.cfg.Log.WarnContext(ctx, "ssh: authorize", "err", err)
		return fatal(msgAuthzRetry + "\n")
	}
	if err != nil {
		r.cfg.Log.ErrorContext(ctx, "ssh: authorize", "err", err)
		return fatal(internalMsg(err))
	}
	need := auth.Read
	if service == "git-receive-pack" {
		need = auth.Write
	}
	switch {
	case role < auth.Read:
		return fatal(msgNotFound)
	case role < need:
		return fatal("gitdb: permission denied\n")
	}
	if repo.Tier != "hot" {
		return fatal("gitdb: repository is archived; rehydration arrives with archiving\n")
	}

	if service == "git-receive-pack" {
		return r.sshReceivePack(ctx, repo, p, role, gitProtocol, rw, stderr)
	}
	if strings.Contains(gitProtocol, "version=2") {
		err = r.sshUploadPackV2(ctx, repo, gitProtocol, rw)
	} else {
		_, err = r.uploadPackAny(ctx, repo, transport.UploadPackHeader{GitProtocol: gitProtocol, Stateful: true}, rw, rw)
	}
	switch {
	case err == nil:
		return exitOK
	case errors.Is(err, errNoReplica), errors.Is(err, transport.ErrUnavailable):
		return fatal("gitdb: no replica available, retry\n")
	default:
		r.cfg.Log.WarnContext(ctx, "ssh: upload-pack", "err", err)
		return fatal("gitdb: upload-pack failed\n")
	}
}

// sshUploadPackV2 serves protocol v2 as a series of stateless exchanges, one per command, all
// on the replica that served the capability advertisement and at its generation. Each fetch
// therefore goes through the same want check as over HTTP (F5), and the session's reads stay
// consistent with each other without a session token: the connection is the session.
func (r *Router) sshUploadPackV2(ctx context.Context, repo Repo, gitProtocol string, rw io.ReadWriter) error {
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
		hdr := transport.UploadPackHeader{Repo: repo.ID, GitProtocol: gitProtocol, MinGeneration: pin.gen}
		op, in, out := r.beginRead(ctx, "fetch", repo, bytes.NewReader(req), rw)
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
