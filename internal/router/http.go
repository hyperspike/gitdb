package router

import (
	"compress/gzip"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"regexp"
	"strings"
	"time"

	"github.com/hyperspike/gitdb/internal/auth"
	"github.com/hyperspike/gitdb/internal/pgerr"
	"github.com/hyperspike/gitdb/internal/pktline"
	"github.com/hyperspike/gitdb/internal/telemetry"
)

// segment is one lowercase path component of an org or repo name.
var segment = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,99}$`)

// parseGitPath splits "/org/name[.git]/<rest>" into the repo path and the git endpoint.
func parseGitPath(p string) (repoPath, endpoint string, ok bool) {
	for _, ep := range []string{"/info/refs", "/git-upload-pack", "/git-receive-pack"} {
		if base, found := strings.CutSuffix(p, ep); found {
			repoPath, ok := normalizeRepoPath(base)
			if !ok {
				return "", "", false
			}
			return repoPath, strings.TrimPrefix(ep, "/"), true
		}
	}
	return "", "", false
}

// normalizeRepoPath turns "/org/name[.git]" (any case, slashes either side) into "org/name".
func normalizeRepoPath(base string) (string, bool) {
	base = strings.TrimSuffix(strings.Trim(base, "/"), ".git")
	parts := strings.Split(strings.ToLower(base), "/")
	if len(parts) != 2 {
		return "", false
	}
	for _, s := range parts {
		if !segment.MatchString(s) || strings.Contains(s, "..") || strings.HasSuffix(s, ".git") {
			return "", false
		}
	}
	return parts[0] + "/" + parts[1], true
}

// ServeHTTP serves git's smart HTTP protocol (M1.R2).
func (r *Router) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	repoPath, endpoint, ok := parseGitPath(req.URL.Path)
	if !ok {
		http.NotFound(w, req)
		return
	}
	var service string
	switch {
	case endpoint == "info/refs" && req.Method == http.MethodGet:
		service = req.URL.Query().Get("service")
		if service != "git-upload-pack" && service != "git-receive-pack" {
			http.Error(w, "dumb HTTP is not supported", http.StatusForbidden)
			return
		}
	case (endpoint == "git-upload-pack" || endpoint == "git-receive-pack") && req.Method == http.MethodPost:
		service = endpoint
		if req.Header.Get("Content-Type") != "application/x-"+service+"-request" {
			http.Error(w, "bad content type", http.StatusUnsupportedMediaType)
			return
		}
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	ctx := telemetry.WithUserAgent(telemetry.WithClientAddr(req.Context(), r.clientAddr(req)), req.UserAgent())
	gitProtocol := req.Header.Get("Git-Protocol")
	// refused records a refusal before the service ran (M5.E2). An anonymous request answered
	// with a challenge is parked instead (challenged): git sends one ahead of every
	// authenticated session, and its retry with credentials drops it.
	svc := strings.TrimPrefix(service, "git-")
	refused := func(p *auth.Principal, repo *Repo, reason, detail string) {
		r.refused(ctx, viaHTTP, svc, p, repo, repoPath, gitProtocol, reason, detail)
	}

	// Authenticate, resolve, authorize. A repo the caller can't read is 404 rather than 403,
	// so names don't leak (M1.I2); an anonymous caller is asked for credentials first.
	var p *auth.Principal
	if secret, has := auth.Credentials(req); has {
		r.retried(ctx, repoPath) // whatever comes of it, this is git's retry, not a probe
		var err error
		if p, err = r.cfg.Auth.AuthenticateFrom(ctx, secret, req.RemoteAddr); err != nil {
			if errors.Is(err, auth.ErrRateLimited) {
				refused(nil, nil, reasonUnauthenticated, "rate limited")
				w.Header().Set("Retry-After", "60")
				http.Error(w, err.Error(), http.StatusTooManyRequests)
				return
			}
			if errors.Is(err, auth.ErrIssuerUnavailable) {
				r.cfg.Log.WarnContext(ctx, "authenticate", "err", err)
				http.Error(w, "token issuer unreachable, retry later", http.StatusServiceUnavailable)
				return
			}
			if !errors.Is(err, auth.ErrUnauthenticated) {
				r.internal(w, req, "authenticate", err)
				return
			}
			refused(nil, nil, reasonUnauthenticated, "invalid credentials")
			challenge(w)
			return
		}
	}
	repo, err := r.cfg.Store.ResolveRepo(ctx, repoPath)
	if errors.Is(err, ErrNotFound) {
		if p == nil {
			r.challenged(ctx, svc, nil, repoPath, gitProtocol)
			challenge(w)
		} else {
			refused(p, nil, reasonNotFound, "no such repository")
			http.NotFound(w, req)
		}
		return
	}
	if err != nil {
		r.internal(w, req, "resolve repo", err)
		return
	}
	ctx = withCaller(telemetry.WithRepoID(ctx, int64(repo.ID)), viaHTTP, p)
	role, count, err := r.roleCounted(ctx, repo, p)
	if errors.Is(err, ErrAuthzUnavailable) {
		r.cfg.Log.WarnContext(ctx, "authorize", "err", err)
		w.Header().Set("Retry-After", "1")
		http.Error(w, "authorization is unavailable; retry", http.StatusServiceUnavailable)
		return
	}
	if err != nil {
		r.internal(w, req, "authorize", err)
		return
	}
	need := auth.Read
	if service == "git-receive-pack" {
		need = auth.Write
	}
	switch {
	case role >= need:
	case p == nil:
		r.challenged(ctx, svc, &repo, repoPath, gitProtocol)
		challenge(w)
		return
	case role < auth.Read:
		refused(p, &repo, reasonNotFound, "no read access")
		http.NotFound(w, req)
		return
	default:
		refused(p, &repo, reasonForbidden, "permission denied")
		http.Error(w, "permission denied", http.StatusForbidden)
		return
	}
	if repo.Tier != "hot" {
		http.Error(w, "repository is archived; rehydration arrives with archiving", http.StatusServiceUnavailable)
		return
	}

	ctx = withCounting(ctx, count, repo, p, viaHTTP, gitProtocol)
	// countFailed answers an exchange the provider refused or couldn't count. A refusal is an
	// ERR packet, which git shows ("remote error: ..."), as it shows no body with a 403.
	countFailed := func(err error) {
		var refused *exchangeRefused
		if errors.As(err, &refused) {
			pw := pktline.NewWriter(w)
			if endpoint == "info/refs" {
				w.Header().Set("Content-Type", "application/x-"+service+"-advertisement")
				_ = pw.Line("# service=%s", service)
				_ = pw.Flush()
			} else {
				w.Header().Set("Content-Type", "application/x-"+service+"-result")
			}
			_ = pw.Line("ERR %s", refused.msg)
			return
		}
		r.cfg.Log.WarnContext(ctx, "count an exchange", "err", err)
		w.Header().Set("Retry-After", "1")
		http.Error(w, "authorization is unavailable; retry", http.StatusServiceUnavailable)
	}
	if endpoint == "info/refs" && service == "git-upload-pack" {
		if err := r.countExchange(ctx, svcUploadPack, kindAdvertise, sniffed{}, true); err != nil {
			countFailed(err)
			return
		}
	}

	w.Header().Set("Cache-Control", "no-cache, max-age=0, must-revalidate")
	if endpoint == "info/refs" {
		w.Header().Set("Content-Type", "application/x-"+service+"-advertisement")
		pw := pktline.NewWriter(w)
		_ = pw.Line("# service=%s", service)
		_ = pw.Flush()
		if service == "git-receive-pack" {
			_, refs, err := r.cfg.Store.Refs(ctx, repo)
			if err != nil {
				r.cfg.Log.ErrorContext(ctx, "advertise: read refs", "err", err)
				return
			}
			_ = writeReceivePackAdvertisement(pw, refs, repo.ObjectFormat)
			return
		}
		if err := r.uploadPack(ctx, repo, gitProtocol, true, nil, w); err != nil {
			r.cfg.Log.WarnContext(ctx, "advertise: upload-pack", "err", err)
		}
		return
	}

	body := io.Reader(req.Body)
	if req.Header.Get("Content-Encoding") == "gzip" {
		gz, err := gzip.NewReader(req.Body)
		if err != nil {
			http.Error(w, "bad gzip body", http.StatusBadRequest)
			return
		}
		defer func() { _ = gz.Close() }()
		body = gz
	}
	if service == "git-upload-pack" && counted(ctx) {
		q, all, err := readRequest(body)
		if err != nil {
			http.Error(w, "bad request body", http.StatusBadRequest)
			return
		}
		if err := r.countExchange(ctx, svcUploadPack, q.kind(), q, true); err != nil {
			countFailed(err)
			return
		}
		body = all
	}
	w.Header().Set("Content-Type", "application/x-"+service+"-result")
	if service == "git-upload-pack" {
		if err := r.uploadPack(ctx, repo, gitProtocol, false, body, w); err != nil {
			if errors.Is(err, errNoReplica) {
				http.Error(w, "no replica available, retry", http.StatusServiceUnavailable)
			}
			r.cfg.Log.WarnContext(ctx, "upload-pack", "err", err)
		}
		return
	}
	r.receivePack(ctx, w, repo, p, role, gitProtocol, body)
}

func (r *Router) receivePack(ctx context.Context, w http.ResponseWriter, repo Repo, p *auth.Principal, role auth.Role, gitProtocol string, body io.Reader) {
	start := time.Now()
	req, err := readPushRequest(body, repo.ObjectFormat)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if len(req.Commands) == 0 {
		return
	}
	// Progress goes out while the pack is still arriving.
	rc := http.NewResponseController(w)
	_ = rc.EnableFullDuplex()
	// Send the status line now, before the commit point. curl silently resends a request
	// whose reused connection closed before any response byte. If this router then died after
	// the commit, the resend would be a second push, rejected as stale, and the client would
	// be told "rejected" for a push that landed. Once a byte has gone out, a dropped connection
	// is an error the client sees (F7), never a silent resend.
	w.WriteHeader(http.StatusOK)
	_ = rc.Flush()
	pw := pktline.NewWriter(w)
	sideband := req.Caps.Has("side-band-64k")
	var prog *progress
	if sideband && !req.Caps.Has("quiet") {
		prog = &progress{w: pw}
	}
	res := r.push(ctx, repo, p, role, req, prog)
	r.pushed(ctx, viaHTTP, repo, p, gitProtocol, start, res)
	// Read what's left of the pack, so the client sees our report rather than a reset.
	_, _ = io.Copy(io.Discard, io.LimitReader(req.Pack, r.cfg.MaxPackInputSize+1))
	if req.Caps.Has("report-status") {
		_ = writeReport(pw, sideband, res.unpack, res.cmds)
	}
}

func challenge(w http.ResponseWriter) {
	w.Header().Set("WWW-Authenticate", `Basic realm="gitdb"`)
	http.Error(w, "authentication required", http.StatusUnauthorized)
}

// internal answers a failure the client can't fix. PostgreSQL being unreachable, as during a
// failover (F12), is 503 with wording that says to retry (plan §8; found in the M4.G1
// rehearsal, where ref advertisements answered 500 "internal error" for the failover's 20s).
func (r *Router) internal(w http.ResponseWriter, req *http.Request, what string, err error) {
	if pgerr.Unavailable(err) {
		r.cfg.Log.WarnContext(req.Context(), what, "err", err)
		w.Header().Set("Retry-After", "5")
		http.Error(w, msgUnavailable, http.StatusServiceUnavailable)
		return
	}
	r.cfg.Log.ErrorContext(req.Context(), what, "err", err)
	http.Error(w, "internal error", http.StatusInternalServerError)
}

const msgUnavailable = "gitdb: temporarily unavailable, retry"

// internalMsg is the SSH counterpart of internal's answer: the line for stderr.
func internalMsg(err error) string {
	if pgerr.Unavailable(err) {
		return msgUnavailable + "\n"
	}
	return "gitdb: internal error\n"
}

// clientAddr is req's client: its peer, or, when the peer is a trusted proxy, the address
// X-Forwarded-For gives before the trusted proxies it lists, right to left.
func (r *Router) clientAddr(req *http.Request) string {
	trusted := func(a string) bool {
		if h, _, err := net.SplitHostPort(a); err == nil {
			a = h
		}
		ip, err := netip.ParseAddr(a)
		if err != nil {
			return false
		}
		ip = ip.Unmap()
		for _, p := range r.cfg.TrustedProxies {
			if p.Contains(ip) {
				return true
			}
		}
		return false
	}
	if len(r.cfg.TrustedProxies) == 0 || !trusted(req.RemoteAddr) {
		return req.RemoteAddr
	}
	var hops []string
	for _, v := range req.Header.Values("X-Forwarded-For") {
		for h := range strings.SplitSeq(v, ",") {
			if h = strings.TrimSpace(h); h != "" {
				hops = append(hops, h)
			}
		}
	}
	for i := len(hops) - 1; i >= 0; i-- {
		if !trusted(hops[i]) {
			if _, err := netip.ParseAddr(hops[i]); err != nil {
				return req.RemoteAddr // a malformed hop: believe nothing past it
			}
			return hops[i]
		}
	}
	return req.RemoteAddr
}
