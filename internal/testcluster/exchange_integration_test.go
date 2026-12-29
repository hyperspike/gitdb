//go:build integration

package testcluster

import (
	"context"
	"errors"
	"net"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc"

	authzv1 "github.com/hyperspike/gitdb/api/gen/gitdb/authz/v1"
	gitv1 "github.com/hyperspike/gitdb/api/gen/gitdb/git/v1"
	"github.com/hyperspike/gitdb/internal/authzprovider"
)

// countingForge is a fake AuthzProvider that counts exchanges, as a forge with rules over
// clones and fetches does: everyone signed in may read and write; while count is on, its role answers
// say so, and CountExchange notes each exchange and refuses the kinds in refuse, or fails.
type countingForge struct {
	mu      sync.Mutex
	count   bool
	fail    bool
	refuse  map[string]bool
	roles   int      // Check calls with no ref: role answers
	reports bool     // the last Check said the router counts exchanges
	got     []string // "transport/kind" of each exchange counted
}

func (f *countingForge) Check(_ context.Context, r authzprovider.Request) (authzprovider.Decision, time.Duration, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if r.Ref == "" {
		f.roles++
	}
	f.reports = r.CountsExchanges
	return authzprovider.Decision{Allow: r.Principal != 0, Count: f.count}, time.Hour, nil
}

func (f *countingForge) CountExchange(_ context.Context, _ authzprovider.Request, x authzprovider.Exchange) (authzprovider.Decision, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.fail {
		return authzprovider.Decision{}, errors.New("no counter")
	}
	if (x.Kind == "push") != (x.Service == "receive-pack") {
		return authzprovider.Decision{}, errors.New("kind " + x.Kind + " of service " + x.Service)
	}
	f.got = append(f.got, x.Transport+"/"+x.Kind)
	if f.refuse[x.Kind] {
		return authzprovider.Decision{Reason: "over the limit"}, nil
	}
	return authzprovider.Decision{Allow: true}, nil
}

// drain reads and drops records until none comes for idle.
func (s *accessStream) drain(idle time.Duration) {
	s.t.Helper()
	for {
		select {
		case r := <-s.ch:
			s.cursor = r.GetCursor()
		case err := <-s.errc:
			s.t.Fatalf("stream ended: %v", err)
		case <-time.After(idle):
			return
		}
	}
}

func (f *countingForge) set(fn func(f *countingForge)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn(f)
}

func (f *countingForge) state() (got []string, roles int, reports bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.got), f.roles, f.reports
}

// CountExchange (authz.proto): with no answer marked, no exchange is counted; with one, every
// exchange git_access records is counted once, with the kind it records, over HTTPS and SSH
// (v0 and v2) and for pushes, though the role answers stay cached; a refused exchange isn't
// served and is recorded as refused; one the forge can't count fails as retryable.
func TestCountExchange(t *testing.T) {
	needSSH(t)
	sock := filepath.Join(shortTempDir(t), "authz.sock")
	lis, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	f := &countingForge{refuse: map[string]bool{}}
	srv := grpc.NewServer()
	prov := authzprovider.Register(srv, f)
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)

	c := New(t, Options{Nodes: 3, Routers: 1, Env: []string{"GITDB_AUTHZ_PROVIDER_ADDR=unix://" + sock}})
	c.Seed("acme/api", false)
	tok := c.Token("alice", "acme", "")
	key := c.SSHKey("alice", "acme", "", "")
	alice := c.User("alice", "acme", "")
	root := c.Token("root", "", "")
	if _, err := c.DB.Super.Exec(tctx(t), `UPDATE principals SET is_site_admin = true WHERE name = 'root'`); err != nil {
		t.Fatal(err)
	}
	eventually(t, "router watching the provider", func() bool { return prov.Watchers() > 0 })

	g := newGitClient(t)
	asAlice := g.ssh(key)
	httpURL, sshURL := c.RepoURL(0, "acme/api", tok), c.SSHURL(0, "acme/api")
	src := t.TempDir()
	g.run(src, "init", "-q")
	g.commit(src, "a", "1")
	// Every way to read and write, each one run by work().
	work := func() {
		t.Helper()
		g.run(src, "push", "-q", httpURL, "main")
		dst := t.TempDir()
		g.run(dst, "clone", "-q", httpURL, ".")
		g.run(t.TempDir(), "-c", "protocol.version=0", "clone", "-q", httpURL, ".")
		g.run(dst, "ls-remote", "-q", "origin")
		g.commit(src, "a", "x"+time.Now().Format(time.RFC3339Nano))
		asAlice.run(src, "push", "-q", sshURL, "main")
		g.run(dst, "fetch", "-q", "origin")
		for _, v := range []string{"0", "2"} {
			sdst := t.TempDir()
			asAlice.run(sdst, "-c", "protocol.version="+v, "clone", "-q", sshURL, ".")
			g.commit(src, "a", "y"+v+time.Now().Format(time.RFC3339Nano))
			g.run(src, "push", "-q", httpURL, "main")
			asAlice.run(sdst, "-c", "protocol.version="+v, "fetch", "-q", "origin")
			asAlice.run(sdst, "-c", "protocol.version="+v, "ls-remote", "-q", "origin")
		}
	}

	// Not marked: nothing is counted, and the router says it would count.
	work()
	if got, _, reports := f.state(); len(got) != 0 || !reports {
		t.Fatalf("counted %v with no answer marked; counts_exchanges sent = %v", got, reports)
	}

	// Marked: the counts are git_access's, exchange for exchange.
	ev := gitv1.NewEventServiceClient(c.APIConn(0))
	stream := openAccess(bearer(tctx(t), root), t, ev, &gitv1.StreamGitAccessRequest{StartAtNow: true})
	f.set(func(f *countingForge) { f.count = true })
	prov.Invalidate(&authzv1.Invalidation{All: true})
	eventually(t, "the marked answer", func() bool {
		_, _ = g.try(t.TempDir(), "ls-remote", httpURL)
		got, _, _ := f.state()
		return len(got) > 0
	})
	stream.drain(2 * time.Second) // the probes', some made before the mark
	before, roles0, _ := f.state()
	work()
	got, roles, _ := f.state()
	got = got[len(before):]
	records := stream.until(func(rs []*gitv1.GitAccess) bool { return len(rs) >= len(got) })
	stream.quiet(2 * time.Second)
	var recorded []string
	for i, r := range records {
		if r.GetPrincipalId() != alice || r.GetOutcome() != "ok" {
			t.Fatalf("record %s", show(records[i:i+1]))
		}
		recorded = append(recorded, r.GetTransport()+"/"+r.GetKind())
	}
	slices.Sort(got)
	slices.Sort(recorded)
	if !slices.Equal(got, recorded) {
		t.Fatalf("counted %v\nrecorded %v", got, recorded)
	}
	for _, want := range []string{"http/advertise", "http/ls-refs", "http/clone", "http/fetch", "http/push",
		"ssh/advertise", "ssh/ls-refs", "ssh/clone", "ssh/fetch", "ssh/push"} {
		if !slices.Contains(got, want) {
			t.Errorf("no %s counted: %v", want, got)
		}
	}
	// The role answers are cached as before: one per credential and op, not one per exchange.
	if roles-roles0 > 4 || len(got) < 20 {
		t.Fatalf("%d role answers asked for %d exchanges", roles-roles0, len(got))
	}

	// Refused: clones and pushes stop, and are recorded as refused.
	f.set(func(f *countingForge) { f.refuse = map[string]bool{"clone": true, "push": true} })
	for _, try := range []func() (string, error){
		func() (string, error) { return g.try(t.TempDir(), "clone", "-q", httpURL, ".") },
		func() (string, error) {
			return g.try(t.TempDir(), "-c", "protocol.version=0", "clone", "-q", httpURL, ".")
		},
		func() (string, error) {
			return asAlice.try(t.TempDir(), "-c", "protocol.version=0", "clone", "-q", sshURL, ".")
		},
		func() (string, error) {
			return asAlice.try(t.TempDir(), "-c", "protocol.version=2", "clone", "-q", sshURL, ".")
		},
		func() (string, error) {
			g.commit(src, "a", "refused")
			return g.try(src, "push", "-q", httpURL, "main")
		},
		func() (string, error) { return asAlice.try(src, "push", "-q", sshURL, "main") },
	} {
		if out, err := try(); err == nil || !strings.Contains(out, "over the limit") {
			t.Fatalf("not refused (%v):\n%s", err, out)
		}
	}
	refused := stream.until(func(rs []*gitv1.GitAccess) bool {
		return count(rs, func(r *gitv1.GitAccess) bool { return r.GetOutcome() == "refused" }) >= 6
	})
	for i, r := range refused {
		if r.GetOutcome() == "refused" && (r.GetReason() != "security_rule" || !strings.Contains(r.GetDetail(), "over the limit") ||
			(r.GetKind() != "clone" && r.GetKind() != "push")) {
			t.Errorf("refused record %s", show(refused[i:i+1]))
		}
		if r.GetOutcome() == "ok" && (r.GetKind() == "clone" || r.GetKind() == "push") {
			t.Errorf("a refused exchange ran: %s", show(refused[i:i+1]))
		}
	}

	// The forge can't count: nothing is served, and git is told to retry.
	f.set(func(f *countingForge) { f.fail, f.refuse = true, nil })
	if out, err := g.try(t.TempDir(), "clone", "-q", httpURL, "."); err == nil || !strings.Contains(out, "503") {
		t.Fatalf("HTTPS clone while the forge can't count (%v):\n%s", err, out)
	}
	for _, v := range []string{"0", "2"} {
		if out, err := asAlice.try(t.TempDir(), "-c", "protocol.version="+v, "clone", "-q", sshURL, "."); err == nil || !strings.Contains(out, "retry") {
			t.Fatalf("SSH v%s clone while the forge can't count (%v):\n%s", v, err, out)
		}
	}
}
