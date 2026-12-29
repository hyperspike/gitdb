package router

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/hyperspike/gitdb/internal/auth"
	"github.com/hyperspike/gitdb/internal/telemetry"
)

// Git access records (M5.E2): the router writes one per upload-pack exchange and one per
// refusal to git_access, which EventService.StreamGitAccess streams. The access log (M4.O3)
// is unchanged; this is its queryable, streamable twin.

// Kinds, services and outcomes of git_access (migration 0044).
const (
	kindClone     = "clone"
	kindFetch     = "fetch"
	kindLsRefs    = "ls-refs"
	kindAdvertise = "advertise"
	kindPush      = "push"
	kindAuth      = "auth"

	svcUploadPack  = "upload-pack"
	svcReceivePack = "receive-pack"

	outcomeOK      = "ok"
	outcomeRefused = "refused"
)

// Refusal reasons.
const (
	reasonUnauthenticated = "unauthenticated"
	reasonForbidden       = "forbidden"
	reasonNotFound        = "not_found"
	reasonRefRule         = "ref_rule"
	reasonPolicy          = "policy"
	reasonSecret          = "secret"
)

// sniffLimit bounds how much of a request the sniffer parses. Parsing keeps no more than one
// pkt-line's first bytes, so the bound is on work, not memory. Counts past it are low.
const sniffLimit = 1 << 20

// sniffPrefix is how much of a pkt-line the sniffer looks at: enough for every keyword.
const sniffPrefix = 32

// sniffer counts what an upload-pack request asks for as it passes to the node: wants and
// haves, whether it deepens or filters, and the protocol v2 command. It never buffers the
// stream. An SSH session's request copy can outlive the exchange, so the state is locked.
type sniffer struct {
	r io.Reader

	mu      sync.Mutex
	stopped bool
	seen    int
	hdr     [4]byte
	nh      int    // header bytes read
	left    int    // payload bytes left of the current pkt-line
	line    []byte // its first sniffPrefix bytes
	req     sniffed
}

// sniffed is what a request asked for.
type sniffed struct {
	body    bool   // a request was sent at all
	command string // protocol v2 command; "" for v0
	wants   int32
	haves   int32
	shallow bool
	filter  bool
}

func newSniffer(r io.Reader) *sniffer { return &sniffer{r: r, line: make([]byte, 0, sniffPrefix)} }

func (s *sniffer) Read(p []byte) (int, error) {
	n, err := s.r.Read(p)
	if n > 0 {
		s.feed(p[:n])
	}
	return n, err
}

func (s *sniffer) feed(b []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stopped {
		return
	}
	s.req.body = true
	if s.seen += len(b); s.seen > sniffLimit {
		s.stopped = true
	}
	for len(b) > 0 && !s.stopped {
		if s.left == 0 {
			k := copy(s.hdr[s.nh:], b)
			s.nh += k
			b = b[k:]
			if s.nh < 4 {
				return
			}
			s.nh = 0
			n, err := strconv.ParseUint(string(s.hdr[:]), 16, 16)
			switch {
			case err != nil:
				s.stopped = true // not pkt-lines: say nothing more
			case n < 4:
				// flush, delim, response-end: nothing to count
			default:
				s.left, s.line = int(n)-4, s.line[:0]
				if s.left == 0 {
					s.line1(nil) // an empty line
				}
			}
			continue
		}
		k := min(s.left, len(b))
		if room := sniffPrefix - len(s.line); room > 0 {
			s.line = append(s.line, b[:min(k, room)]...)
		}
		s.left -= k
		b = b[k:]
		if s.left == 0 {
			s.line1(bytes.TrimSuffix(s.line, []byte("\n")))
		}
	}
}

func (s *sniffer) line1(l []byte) {
	switch {
	case bytes.HasPrefix(l, []byte("want ")), bytes.HasPrefix(l, []byte("want-ref ")):
		s.req.wants++
	case bytes.HasPrefix(l, []byte("have ")):
		s.req.haves++
	case bytes.HasPrefix(l, []byte("shallow ")), bytes.HasPrefix(l, []byte("deepen")):
		s.req.shallow = true
	case bytes.HasPrefix(l, []byte("filter")):
		s.req.filter = true
	case bytes.HasPrefix(l, []byte("command=")):
		s.req.command = string(l[len("command="):])
	case bytes.Equal(l, []byte("done")):
		s.stopped = true // the last line of a fetch request
	}
}

// result returns what was seen so far.
func (s *sniffer) result() sniffed {
	if s == nil {
		return sniffed{}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.req
}

// kind classes the request: ls-refs, a clone (wants and no haves), a fetch (haves), or an
// advertisement (no request, a v0 session that wanted nothing, or another v2 command).
func (q sniffed) kind() string {
	switch {
	case q.command == "ls-refs":
		return kindLsRefs
	case q.command != "" && q.command != "fetch":
		return kindAdvertise
	case q.haves > 0:
		return kindFetch
	case q.wants > 0:
		return kindClone
	case q.command == "fetch":
		return kindFetch
	}
	return kindAdvertise
}

// gitAccessQueue and gitAccessBatch bound the writer: records waiting, and rows per statement.
const (
	gitAccessQueue = 10000
	gitAccessBatch = 500
	gitAccessFlush = time.Second
)

// gitAccessWriter batches records into git_access off the request path: a full queue drops
// the record and counts it, so a slow database never holds up a fetch.
type gitAccessWriter struct {
	write   func(context.Context, []GitAccess) error
	log     *slog.Logger
	q       chan GitAccess
	every   time.Duration
	batch   int
	dropped *prometheus.CounterVec
	written prometheus.Counter
}

func newGitAccessWriter(write func(context.Context, []GitAccess) error, log *slog.Logger, queue int) *gitAccessWriter {
	return &gitAccessWriter{write: write, log: log, q: make(chan GitAccess, queue), every: gitAccessFlush, batch: gitAccessBatch,
		dropped: prometheus.NewCounterVec(prometheus.CounterOpts{Name: "gitdb_git_access_dropped_total",
			Help: "Git access records not written (M5.E2): the queue was full, or the batch's write failed."}, []string{"reason"}),
		written: prometheus.NewCounter(prometheus.CounterOpts{Name: "gitdb_git_access_written_total",
			Help: "Git access records written to git_access (M5.E2)."}),
	}
}

// add queues rec, or drops it when the queue is full.
func (w *gitAccessWriter) add(rec GitAccess) {
	select {
	case w.q <- rec:
	default:
		w.dropped.WithLabelValues("queue_full").Inc()
	}
}

// run writes batches until ctx ends, then what is left, within a few seconds.
func (w *gitAccessWriter) run(ctx context.Context) {
	t := time.NewTicker(w.every) // real time: it paces writes to PostgreSQL
	defer t.Stop()
	buf := make([]GitAccess, 0, w.batch)
	flush := func(ctx context.Context) {
		if len(buf) == 0 {
			return
		}
		if err := w.write(ctx, buf); err != nil {
			w.dropped.WithLabelValues("write_failed").Add(float64(len(buf)))
			w.log.WarnContext(ctx, "git access: write failed; records dropped", "records", len(buf), "err", err)
		} else {
			w.written.Add(float64(len(buf)))
		}
		buf = buf[:0]
	}
	for {
		select {
		case <-ctx.Done():
			fctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancel()
			for {
				select {
				case rec := <-w.q:
					if buf = append(buf, rec); len(buf) >= w.batch {
						flush(fctx)
					}
				default:
					flush(fctx)
					return
				}
			}
		case rec := <-w.q:
			if buf = append(buf, rec); len(buf) >= w.batch {
				flush(ctx)
			}
		case <-t.C:
			flush(ctx)
		}
	}
}

// RunGitAccess writes git access records until ctx ends, and records parked challenges whose
// hold passed. Without it, none are written. When ctx ends, every parked challenge is
// written, then what is queued.
func (r *Router) RunGitAccess(ctx context.Context) {
	if r.access == nil {
		return
	}
	parked := make(chan struct{})
	go func() { r.challenges.run(ctx); close(parked) }()
	wctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	defer cancel()
	go func() { <-parked; cancel() }()
	r.access.run(wctx)
}

// GitAccessCommitted wakes the git access streams (NOTIFY gitdb_git_access, or a reconnect).
func (r *Router) GitAccessCommitted() { r.gitAccess.Notify() }

// clean makes s fit a text column: valid UTF-8, no NULs, at most n bytes.
func clean(s string, n int) string {
	s = strings.ToValidUTF8(strings.ReplaceAll(s, "\x00", ""), "\uFFFD")
	if len(s) > n {
		s = strings.ToValidUTF8(s[:n], "")
	}
	return s
}

// newAccess starts a record from what the context carries: the client, its user agent and the
// trace, and p.
func (r *Router) newAccess(ctx context.Context, via, service string, p *auth.Principal, at time.Time) GitAccess {
	a := GitAccess{At: at, Transport: via, Service: service, ClientIP: telemetry.ClientAddr(ctx),
		UserAgent: clean(telemetry.UserAgent(ctx), 256), TraceID: telemetry.TraceID(ctx)}
	if p != nil {
		a.Principal, a.Credential, a.AuthMethod, a.ActingFor = p.ID, p.CredentialID, p.Method, p.ActingFor
	}
	return a
}

// record queues a, if git access records are on.
func (r *Router) record(a GitAccess) {
	if r.access == nil {
		return
	}
	a.RepoPath, a.Detail, a.Ref, a.GitProtocol = clean(a.RepoPath, 256), clean(a.Detail, 1024), clean(a.Ref, 1024), clean(a.GitProtocol, 256)
	r.access.add(a)
}

// refused records a request refused at the front door, before the service ran. repo is nil
// when the path didn't resolve; path is then the path asked for.
func (r *Router) refused(ctx context.Context, via, service string, p *auth.Principal, repo *Repo, path, gitProtocol, reason, detail string) {
	if r.access == nil {
		return
	}
	a := r.newAccess(ctx, via, service, p, time.Now())
	a.Kind, a.Outcome, a.Reason, a.Detail, a.RepoPath, a.GitProtocol = kindAuth, outcomeRefused, reason, detail, path, gitProtocol
	if repo != nil {
		a.Org, a.Repo, a.RepoPath = repo.Org, repo.ID, repo.Path
	}
	r.record(a)
}

// challengeKey is the key a challenge is parked under: the client's address and the path.
func challengeKeyOf(ctx context.Context, path string) challengeKey {
	return challengeKey{ip: telemetry.ClientAddr(ctx), path: path}
}

// challenged parks an anonymous request answered with a challenge (challenges.go). repo is
// nil when the path didn't resolve.
func (r *Router) challenged(ctx context.Context, service string, repo *Repo, path, gitProtocol string) {
	if r.challenges == nil {
		return
	}
	a := r.newAccess(ctx, viaHTTP, service, nil, time.Now())
	a.Kind, a.Outcome, a.Reason, a.RepoPath, a.GitProtocol = kindAuth, outcomeRefused, reasonAnonymous, path, gitProtocol
	if repo != nil {
		a.Org, a.Repo, a.RepoPath = repo.Org, repo.ID, repo.Path
	}
	r.challenges.park(challengeKeyOf(ctx, path), a)
}

// retried drops the challenge parked for this client and path: git's retry with credentials.
func (r *Router) retried(ctx context.Context, path string) {
	if r.challenges != nil {
		r.challenges.retried(challengeKeyOf(ctx, path))
	}
}

// pushed records a push: one record of the push that committed, outcome ok, so the credential
// that pushed is seen where it was used from as a fetch's is (a forge sights SSH keys from
// these); or, when some of its refs were refused for access, a ref rule, the policy hook or
// the secret scan, one refused record naming the first such ref and its message. A push that
// committed nothing and refused nothing (stale refs, a failed unpack) isn't recorded.
func (r *Router) pushed(ctx context.Context, via string, repo Repo, p *auth.Principal, gitProtocol string, start time.Time, res pushResult) {
	if r.access == nil {
		return
	}
	var first *command
	n, ok := 0, 0
	for _, c := range res.cmds {
		if c.refusal != "" {
			if first == nil {
				first = c
			}
			n++
		} else if c.Result == "" {
			ok++
		}
	}
	a := r.newAccess(ctx, via, svcReceivePack, p, start)
	switch {
	case first != nil:
		a.Kind, a.Outcome, a.Reason, a.Ref, a.Detail = kindPush, outcomeRefused, first.refusal, first.Name, first.refusalMsg
		if n > 1 {
			a.Detail += " (and " + strconv.Itoa(n-1) + " more refs)"
		}
	case res.gen != 0:
		a.Kind, a.Outcome = kindPush, outcomeOK
		for _, c := range res.cmds {
			if c.Result == "" {
				a.Ref = c.Name
				break
			}
		}
		if ok > 1 {
			a.Detail = strconv.Itoa(ok) + " refs"
		}
	default:
		return
	}
	a.Org, a.Repo, a.RepoPath, a.GitProtocol = repo.Org, repo.ID, repo.Path, gitProtocol
	a.Duration = time.Since(start)
	r.record(a)
}
