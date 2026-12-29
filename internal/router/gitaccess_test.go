package router

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jonboulle/clockwork"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/hyperspike/gitdb/internal/auth"
	"github.com/hyperspike/gitdb/internal/pktline"
	"github.com/hyperspike/gitdb/internal/transport"
)

const oid = "0123456789abcdef0123456789abcdef01234567"

// request frames lines as pkt-lines: "" is a flush, "-" a delim.
func request(lines ...string) []byte {
	var b bytes.Buffer
	w := pktline.NewWriter(&b)
	for _, l := range lines {
		switch l {
		case "":
			_ = w.Flush()
		case "-":
			_ = w.Delim()
		default:
			_ = w.Line("%s", l)
		}
	}
	return b.Bytes()
}

// sniff passes req through a sniffer in reads of chunk bytes, as a network would split it.
func sniff(t *testing.T, req []byte, chunk int) sniffed {
	t.Helper()
	s := newSniffer(&splitReader{b: req, n: chunk})
	got, err := io.ReadAll(s)
	if err != nil || !bytes.Equal(got, req) {
		t.Fatalf("sniffer changed the stream: %v", err)
	}
	return s.result()
}

type splitReader struct {
	b []byte
	n int
}

func (c *splitReader) Read(p []byte) (int, error) {
	if len(c.b) == 0 {
		return 0, io.EOF
	}
	n := copy(p[:min(len(p), c.n)], c.b)
	c.b = c.b[n:]
	return n, nil
}

// M5.E2: the request decides the kind, for protocol v0 and v2, however the bytes arrive.
func TestSniffKind(t *testing.T) {
	for _, c := range []struct {
		name                   string
		req                    []byte
		kind                   string
		wants, haves           int32
		shallow, filter, empty bool
	}{
		{name: "no body", req: nil, kind: kindAdvertise, empty: true},
		{name: "v0 clone", req: request("want "+oid+" multi_ack side-band-64k ofs-delta", "want "+oid, "", "done"), kind: kindClone, wants: 2},
		{name: "v0 fetch", req: request("want "+oid+" multi_ack", "", "have "+oid, "have "+oid, "have "+oid, "done"), kind: kindFetch, wants: 1, haves: 3},
		{name: "v0 negotiation round", req: request("want "+oid, "", "have "+oid, ""), kind: kindFetch, wants: 1, haves: 1},
		{name: "v0 shallow clone", req: request("want "+oid+" shallow", "deepen 1", "", "done"), kind: kindClone, wants: 1, shallow: true},
		{name: "v0 deepen of a shallow repo", req: request("want "+oid, "shallow "+oid, "deepen-since 1700000000", "", "have "+oid, "done"),
			kind: kindFetch, wants: 1, haves: 1, shallow: true},
		{name: "v0 partial clone", req: request("want "+oid+" filter", "filter blob:none", "", "done"), kind: kindClone, wants: 1, filter: true},
		{name: "v0 session wanting nothing", req: request(""), kind: kindAdvertise},
		{name: "v2 ls-refs", req: request("command=ls-refs", "agent=git/2.47", "object-format=sha1", "-", "peel", "symrefs", "ref-prefix HEAD", ""),
			kind: kindLsRefs},
		{name: "v2 clone", req: request("command=fetch", "agent=git/2.47", "-", "thin-pack", "ofs-delta", "want "+oid, "want "+oid, "done", ""),
			kind: kindClone, wants: 2},
		{name: "v2 fetch", req: request("command=fetch", "-", "want "+oid, "have "+oid, "done", ""), kind: kindFetch, wants: 1, haves: 1},
		{name: "v2 want-ref", req: request("command=fetch", "-", "want-ref refs/heads/main", "done", ""), kind: kindClone, wants: 1},
		{name: "v2 shallow partial", req: request("command=fetch", "-", "want "+oid, "deepen 1", "filter blob:limit=1m", "done", ""),
			kind: kindClone, wants: 1, shallow: true, filter: true},
		{name: "v2 object-info", req: request("command=object-info", "-", "size", "oid "+oid, ""), kind: kindAdvertise},
	} {
		t.Run(c.name, func(t *testing.T) {
			for _, chunk := range []int{1, 3, 7, 1 << 16} {
				got := sniff(t, c.req, chunk)
				if got.kind() != c.kind || got.wants != c.wants || got.haves != c.haves || got.shallow != c.shallow ||
					got.filter != c.filter || got.body == c.empty {
					t.Fatalf("chunks of %d: %+v (kind %s)", chunk, got, got.kind())
				}
			}
		})
	}
	// Lines after done, and anything that isn't pkt-lines, aren't parsed.
	if got := sniff(t, append(request("want "+oid, "", "done"), request("have "+oid)...), 5); got.haves != 0 {
		t.Fatalf("parsed past done: %+v", got)
	}
	if got := sniff(t, []byte("PACKxyzw"+string(request("want "+oid))), 4); got.wants != 0 {
		t.Fatalf("parsed garbage: %+v", got)
	}
}

// The sniffer stops counting past sniffLimit, and the stream still passes whole.
func TestSniffBounded(t *testing.T) {
	var lines []string
	for range sniffLimit/50 + 1000 {
		lines = append(lines, "have "+oid)
	}
	got := sniff(t, request(append([]string{"want " + oid, ""}, lines...)...), 1<<16)
	if got.haves == 0 || int(got.haves) >= len(lines) || got.kind() != kindFetch {
		t.Fatalf("haves = %d of %d", got.haves, len(lines))
	}
}

type recorder struct {
	mu   sync.Mutex
	recs []GitAccess
}

func (rec *recorder) write(_ context.Context, recs []GitAccess) error {
	rec.mu.Lock()
	defer rec.mu.Unlock()
	rec.recs = append(rec.recs, recs...)
	return nil
}

func (rec *recorder) all() []GitAccess {
	rec.mu.Lock()
	defer rec.mu.Unlock()
	return append([]GitAccess(nil), rec.recs...)
}

// A full queue drops records and counts them; the writer never blocks the caller. What is
// queued is written in batches, and what is left when it stops is written too.
func TestGitAccessWriter(t *testing.T) {
	rec := &recorder{}
	w := newGitAccessWriter(rec.write, slog.New(slog.DiscardHandler), 3)
	for i := range 5 {
		w.add(GitAccess{ID: int64(i)})
	}
	if n := testutil.ToFloat64(w.dropped.WithLabelValues("queue_full")); n != 2 {
		t.Fatalf("dropped %v, want 2", n)
	}
	w.batch, w.every = 2, time.Hour
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { w.run(ctx); close(done) }()
	deadline := time.Now().Add(5 * time.Second)
	for len(rec.all()) < 2 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond) // a full batch goes at once
	}
	if len(rec.all()) != 2 {
		t.Fatalf("written %d, want the first batch of 2", len(rec.all()))
	}
	cancel()
	<-done
	if got := rec.all(); len(got) != 3 || testutil.ToFloat64(w.written) != 3 {
		t.Fatalf("written %v", got)
	}
}

// fakeStore answers what the front door asks before it refuses.
type fakeStore struct {
	Store
	repos map[string]Repo
}

func (f fakeStore) ResolveRepo(_ context.Context, path string) (Repo, error) {
	if r, ok := f.repos[path]; ok {
		return r, nil
	}
	return Repo{}, ErrNotFound
}

func testRouter(st Store) (*Router, *recorder) {
	r := New(Config{Store: st, Log: slog.New(slog.DiscardHandler), GitAccess: true})
	rec := &recorder{}
	r.access.write = rec.write
	return r, rec
}

// drain writes what the router queued.
func (rec *recorder) drain(t *testing.T, r *Router) []GitAccess {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	r.access.run(ctx)
	return rec.all()
}

// noCredentials knows no credentials.
type noCredentials struct{ auth.Store }

func (noCredentials) LookupCredential(context.Context, []byte) (auth.Principal, bool, error) {
	return auth.Principal{}, false, nil
}

// A refusal at the HTTP front door is recorded, with the path asked for when it named no repo.
// The anonymous request git sends before its credentials is answered with a challenge, and
// the request with credentials that follows drops it (challenges.go).
func TestGitAccessFrontDoor(t *testing.T) {
	r, rec := testRouter(fakeStore{})
	r.cfg.Auth = auth.NewAuthenticator(noCredentials{}, time.Minute, clockwork.NewRealClock())
	get := func(token string) int {
		req := httptest.NewRequest(http.MethodGet, "/acme/nope.git/info/refs?service=git-upload-pack", nil)
		req.Header.Set("User-Agent", "git/2.47.0")
		req.Header.Set("Git-Protocol", "version=2")
		req.RemoteAddr = "192.0.2.7:5555"
		if token != "" {
			req.SetBasicAuth("git", token)
		}
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		return w.Code
	}
	if get("") != http.StatusUnauthorized || get("gdb_bogus") != http.StatusUnauthorized {
		t.Fatal("not challenged")
	}
	got := rec.drain(t, r)
	if len(got) != 1 {
		t.Fatalf("records %+v", got)
	}
	a := got[0]
	if a.Kind != kindAuth || a.Outcome != outcomeRefused || a.Reason != reasonUnauthenticated || a.Detail != "invalid credentials" ||
		a.Repo != 0 || a.Org != 0 || a.RepoPath != "acme/nope" || a.Transport != viaHTTP || a.Service != svcUploadPack ||
		a.ClientIP != "192.0.2.7" || a.UserAgent != "git/2.47.0" || a.GitProtocol != "version=2" || a.At.IsZero() {
		t.Fatalf("record %+v", a)
	}
}

// A push with refused refs is one record naming the first; refusals that aren't access, rule,
// policy or secret ones (a stale ref) are not recorded. A push that committed is one ok
// record, naming its first ref and the credential that pushed it.
func TestGitAccessPushRefused(t *testing.T) {
	r, rec := testRouter(fakeStore{})
	repo := Repo{ID: 7, Org: 3, Path: "acme/api"}
	p := &auth.Principal{ID: 11, CredentialID: 12, Method: "token", Scope: auth.Scope{RefPatterns: []string{"refs/heads/dev"}}}
	cmds := []*command{
		{Name: "refs/heads/dev"},
		{Name: "refs/heads/main"},
		{Name: "refs/heads/release"},
		{Name: "refs/tags/v1"},
	}
	rules := []RefRule{{Pattern: "refs/heads/dev", MinRole: auth.Admin}}
	admitRefs(rules, auth.Write, p, cmds[:3])
	cmds[3].Result = msgFetchFirst // precheck's, not a refusal
	if cmds[0].refusal != reasonRefRule || cmds[1].refusal != reasonForbidden || cmds[2].refusal != reasonForbidden {
		t.Fatalf("refusals %q %q %q", cmds[0].refusal, cmds[1].refusal, cmds[2].refusal)
	}
	ctx := withCaller(context.Background(), viaSSH, p)
	r.pushed(ctx, viaSSH, repo, p, "", time.Now(), pushResult{cmds: cmds})
	// Stale, and nothing committed: no record.
	r.pushed(ctx, viaSSH, repo, p, "", time.Now(), pushResult{cmds: []*command{{Name: "x", Result: msgStale}}})
	key := &auth.Principal{ID: 11, CredentialID: 13, Method: "ssh_key"}
	r.pushed(withCaller(context.Background(), viaSSH, key), viaSSH, repo, key, "", time.Now(),
		pushResult{gen: 4, cmds: []*command{{Name: "x", Result: msgStale}, {Name: "refs/heads/ok"}, {Name: "refs/heads/also"}}})
	got := rec.drain(t, r)
	if len(got) != 2 {
		t.Fatalf("records %+v", got)
	}
	a := got[0]
	if a.Kind != kindPush || a.Service != svcReceivePack || a.Outcome != outcomeRefused || a.Reason != reasonRefRule ||
		a.Ref != "refs/heads/dev" || !strings.HasPrefix(a.Detail, msgRefMinRole) || !strings.Contains(a.Detail, "2 more refs") ||
		a.Repo != 7 || a.Org != 3 || a.Principal != 11 || a.Credential != 12 || a.AuthMethod != "token" {
		t.Fatalf("record %+v", a)
	}
	if a := got[1]; a.Kind != kindPush || a.Outcome != outcomeOK || a.Reason != "" || a.Ref != "refs/heads/ok" || a.Detail != "2 refs" ||
		a.Repo != 7 || a.Credential != 13 || a.AuthMethod != "ssh_key" || a.Transport != viaSSH {
		t.Fatalf("push %+v", a)
	}
}

// Every upload-pack exchange is recorded with its kind and counts.
func TestGitAccessRead(t *testing.T) {
	r, rec := testRouter(fakeStore{})
	p := &auth.Principal{ID: 5, Method: "ssh_key"}
	ctx := withCaller(context.Background(), viaSSH, p)
	repo := Repo{ID: 9, Org: 2, Path: "acme/web"}
	op, in, _ := r.beginRead(ctx, "fetch", repo, "version=2", bytes.NewReader(request("command=fetch", "-", "want "+oid, "done", "")), io.Discard)
	if _, err := io.Copy(io.Discard, in); err != nil {
		t.Fatal(err)
	}
	r.endRead(op, transport.NodeID("n1"), 4, nil)
	op, _, _ = r.beginRead(ctx, "advertise", repo, "", nil, io.Discard)
	r.endRead(op, "", 0, errNoReplica)
	got := rec.drain(t, r)
	if len(got) != 2 {
		t.Fatalf("records %+v", got)
	}
	if a := got[0]; a.Kind != kindClone || a.Wants != 1 || a.BytesIn == 0 || a.Node != "n1" || a.Outcome != "ok" || a.Principal != 5 ||
		a.Transport != viaSSH || a.GitProtocol != "version=2" || a.Repo != 9 || a.RepoPath != "acme/web" {
		t.Fatalf("fetch record %+v", a)
	}
	if a := got[1]; a.Kind != kindAdvertise || a.Outcome != "unavailable" || a.Node != "" {
		t.Fatalf("advertise record %+v", a)
	}
}
