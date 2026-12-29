//go:build integration

package testcluster

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc/codes"

	gitv1 "github.com/hyperspike/gitdb/api/gen/gitdb/git/v1"
)

// accessStream reads a StreamGitAccess stream in the background.
type accessStream struct {
	t      *testing.T
	ch     chan *gitv1.StreamGitAccessResponse
	errc   chan error
	cursor string
}

func openAccess(ctx context.Context, t *testing.T, ev gitv1.EventServiceClient, req *gitv1.StreamGitAccessRequest) *accessStream {
	t.Helper()
	ctx, cancel := context.WithCancel(ctx)
	t.Cleanup(cancel)
	st, err := ev.StreamGitAccess(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	s := &accessStream{t: t, ch: make(chan *gitv1.StreamGitAccessResponse, 100), errc: make(chan error, 1)}
	go func() {
		for {
			r, err := st.Recv()
			if err != nil {
				s.errc <- err
				return
			}
			s.ch <- r
		}
	}()
	select {
	case r := <-s.ch:
		if len(r.GetRecords()) != 0 || r.GetCursor() == "" {
			t.Fatalf("first response = %v", r)
		}
		s.cursor = r.GetCursor()
	case err := <-s.errc:
		t.Fatalf("stream: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("no first response")
	}
	return s
}

// until collects records until done says so, or fails after 20s.
func (s *accessStream) until(done func([]*gitv1.GitAccess) bool) []*gitv1.GitAccess {
	s.t.Helper()
	var out []*gitv1.GitAccess
	deadline := time.After(20 * time.Second)
	for !done(out) {
		select {
		case r := <-s.ch:
			s.cursor = r.GetCursor()
			out = append(out, r.GetRecords()...)
		case err := <-s.errc:
			s.t.Fatalf("stream ended: %v", err)
		case <-deadline:
			s.t.Fatalf("records so far: %s", show(out))
		}
	}
	return out
}

// quiet fails if a record arrives within wait.
func (s *accessStream) quiet(wait time.Duration) {
	s.t.Helper()
	deadline := time.After(wait)
	for {
		select {
		case r := <-s.ch:
			if len(r.GetRecords()) > 0 {
				s.t.Fatalf("unexpected records: %s", show(r.GetRecords()))
			}
		case err := <-s.errc:
			s.t.Fatalf("stream ended: %v", err)
		case <-deadline:
			return
		}
	}
}

func show(rs []*gitv1.GitAccess) string {
	var b strings.Builder
	for _, r := range rs {
		fmt.Fprintf(&b, "\n  %d %s/%s %s %s principal=%d repo=%d path=%s wants=%d haves=%d shallow=%v %s %s %q",
			r.GetId(), r.GetTransport(), r.GetService(), r.GetKind(), r.GetOutcome(), r.GetPrincipalId(), r.GetRepositoryId(),
			r.GetRepositoryPath(), r.GetWants(), r.GetHaves(), r.GetShallow(), r.GetReason(), r.GetRef(), r.GetDetail())
	}
	return b.String()
}

func count(rs []*gitv1.GitAccess, keep func(*gitv1.GitAccess) bool) int {
	n := 0
	for _, r := range rs {
		if keep(r) {
			n++
		}
	}
	return n
}

func streamAccessErr(ctx context.Context, ev gitv1.EventServiceClient, req *gitv1.StreamGitAccessRequest) error {
	st, err := ev.StreamGitAccess(ctx, req)
	if err != nil {
		return err
	}
	_, err = st.Recv()
	return err
}

// M5.E2: clones, fetches, ls-refs and advertisements over HTTP and SSH, pushes and
// front-door refusals reach StreamGitAccess and ListGitAccess, for org and site admins only;
// cursors resume, and a cursor retention has passed is OUT_OF_RANGE.
func TestGitAccessStream(t *testing.T) {
	c := New(t, Options{Nodes: 3, Routers: 1})
	api := int64(c.Seed("acme/api", false))
	app := int64(c.Seed("globex/app", false))
	alice := c.Token("alice", "acme", "write")
	rita := c.Token("rita", "acme", "read")
	olga := c.Token("olga", "acme", "admin")
	gus := c.Token("gus", "globex", "write")
	root := c.Token("root", "", "")
	if _, err := c.DB.Super.Exec(tctx(t), `UPDATE principals SET is_site_admin = true WHERE name = 'root'`); err != nil {
		t.Fatal(err)
	}
	ids := map[string]int64{}
	for _, n := range []string{"alice", "rita", "gus"} {
		var id int64
		if err := c.DB.Super.QueryRow(tctx(t), `SELECT id FROM principals WHERE name = $1`, n).Scan(&id); err != nil {
			t.Fatal(err)
		}
		ids[n] = id
	}
	if _, err := c.DB.Super.Exec(tctx(t), `INSERT INTO ref_rules (org_id, repo_id, pattern, min_role)
		SELECT org_id, id, 'refs/heads/protected', 'admin' FROM repos WHERE id = $1`, api); err != nil {
		t.Fatal(err)
	}
	ev := gitv1.NewEventServiceClient(c.APIConn(0))
	org := openAccess(bearer(tctx(t), olga), t, ev, &gitv1.StreamGitAccessRequest{
		Scope: &gitv1.StreamGitAccessRequest_Org{Org: "acme"}, StartAtNow: true})

	g := newGitClient(t)
	src := t.TempDir()
	g.run(src, "init", "-q")
	g.commit(src, "a", "1")
	g.run(src, "push", "-q", c.RepoURL(0, "acme/api", alice), "main")
	g.run(src, "push", "-q", c.RepoURL(0, "globex/app", gus), "main")
	// Each push is recorded: these two that commit, and the refused one.
	wantIn(t, g.pushFails(src, c.RepoURL(0, "acme/api", alice), "main:refs/heads/protected"), "pushing needs admin")
	clone := t.TempDir()
	g.run(clone, "clone", "-q", c.RepoURL(0, "acme/api", rita), ".")
	g.commit(src, "b", "2")
	g.run(src, "push", "-q", c.RepoURL(0, "acme/api", alice), "main")
	g.run(clone, "fetch", "-q", "origin")
	g.run(t.TempDir(), "clone", "-q", "--depth", "1", c.RepoURL(0, "acme/api", rita), ".")
	// gus may not read acme/api: not found, as for a repo that isn't there.
	if out, err := g.try(t.TempDir(), "clone", "-q", c.RepoURL(0, "acme/api", gus), "."); err == nil {
		t.Fatalf("gus cloned acme/api: %s", out)
	}
	if out, err := g.try(t.TempDir(), "clone", "-q", c.RepoURL(0, "acme/nope", gus), "."); err == nil {
		t.Fatalf("gus cloned acme/nope: %s", out)
	}

	byRita := func(kind string) func(*gitv1.GitAccess) bool {
		return func(r *gitv1.GitAccess) bool { return r.GetPrincipalId() == ids["rita"] && r.GetKind() == kind }
	}
	refusedGus := func(r *gitv1.GitAccess) bool { return r.GetPrincipalId() == ids["gus"] && r.GetOutcome() == "refused" }
	got := org.until(func(rs []*gitv1.GitAccess) bool {
		return count(rs, byRita("clone")) >= 2 && count(rs, byRita("fetch")) >= 1 && count(rs, refusedGus) >= 1 &&
			count(rs, func(r *gitv1.GitAccess) bool { return r.GetKind() == "push" }) >= 3
	})
	for _, r := range got {
		if r.GetOrgId() == 0 || r.GetRepositoryId() != api || r.GetRepositoryPath() != "acme/api" || r.GetTransport() != "http" || r.GetAt() == nil {
			t.Errorf("acme record %s", show([]*gitv1.GitAccess{r}))
		}
		switch r.GetKind() {
		case "push":
			if r.GetPrincipalId() != ids["alice"] || r.GetService() != "receive-pack" || r.GetAuthMethod() != "token" || r.GetClientIp() != "127.0.0.1" {
				t.Errorf("push record %s", show([]*gitv1.GitAccess{r}))
			}
			switch r.GetOutcome() {
			case "refused":
				if r.GetReason() != "ref_rule" || r.GetRef() != "refs/heads/protected" || !strings.Contains(r.GetDetail(), "pushing needs admin") {
					t.Errorf("refused push %s", show([]*gitv1.GitAccess{r}))
				}
			case "ok":
				if r.GetReason() != "" || r.GetRef() != "refs/heads/main" {
					t.Errorf("push %s", show([]*gitv1.GitAccess{r}))
				}
			default:
				t.Errorf("push record %s", show([]*gitv1.GitAccess{r}))
			}
		case "auth":
			if r.GetPrincipalId() != ids["gus"] || r.GetReason() != "not_found" || r.GetService() != "upload-pack" {
				t.Errorf("refusal %s", show([]*gitv1.GitAccess{r}))
			}
		case "clone", "fetch", "ls-refs", "advertise":
			if r.GetService() != "upload-pack" || r.GetOutcome() != "ok" || r.GetNode() == "" || r.GetBytesOut() == 0 ||
				!strings.HasPrefix(r.GetUserAgent(), "git/") || r.GetGitProtocol() != "version=2" || r.GetClientIp() != "127.0.0.1" ||
				r.GetAuthMethod() != "token" || r.GetDuration() == nil {
				t.Errorf("read record %s", show([]*gitv1.GitAccess{r}))
			}
		default:
			t.Errorf("record of kind %q", r.GetKind())
		}
	}
	clones := 0
	for _, r := range got {
		if byRita("clone")(r) {
			clones++
			if r.GetWants() == 0 || r.GetHaves() != 0 {
				t.Errorf("clone %s", show([]*gitv1.GitAccess{r}))
			}
		}
		if byRita("fetch")(r) && r.GetHaves() == 0 {
			t.Errorf("fetch without haves %s", show([]*gitv1.GitAccess{r}))
		}
	}
	if count(got, byRita("ls-refs")) < 3 || count(got, byRita("advertise")) < 3 ||
		count(got, func(r *gitv1.GitAccess) bool { return byRita("clone")(r) && r.GetShallow() }) != 1 {
		t.Fatalf("rita's records: %s", show(got))
	}
	// globex's records, and the refusal that named no repo, are not acme's.
	if n := count(got, func(r *gitv1.GitAccess) bool { return r.GetRepositoryId() != api }); n != 0 {
		t.Fatalf("other records in acme's stream: %s", show(got))
	}

	// A site admin streams every org from the start: globex's push, and the clone of a path
	// that isn't there, with repository_id 0.
	all := openAccess(bearer(tctx(t), root), t, ev, &gitv1.StreamGitAccessRequest{})
	everything := all.until(func(rs []*gitv1.GitAccess) bool {
		return count(rs, func(r *gitv1.GitAccess) bool { return r.GetRepositoryPath() == "acme/nope" }) == 1 &&
			count(rs, func(r *gitv1.GitAccess) bool { return r.GetRepositoryId() == app }) == 1 && len(rs) >= len(got)+2
	})
	for _, r := range everything {
		if r.GetRepositoryPath() == "acme/nope" && (r.GetRepositoryId() != 0 || r.GetOrgId() != 0 || r.GetReason() != "not_found" || r.GetPrincipalId() != ids["gus"]) {
			t.Fatalf("unknown path's record %s", show([]*gitv1.GitAccess{r}))
		}
		if r.GetRepositoryId() == app && (r.GetKind() != "push" || r.GetOutcome() != "ok" || r.GetPrincipalId() != ids["gus"]) {
			t.Fatalf("globex's push %s", show([]*gitv1.GitAccess{r}))
		}
	}
	all.quiet(1500 * time.Millisecond)

	// Resuming from a cursor sends only what came after it.
	cursor := all.cursor
	g.run(clone, "fetch", "-q", "origin")
	resumed := openAccess(bearer(tctx(t), root), t, ev, &gitv1.StreamGitAccessRequest{Cursor: cursor})
	more := resumed.until(func(rs []*gitv1.GitAccess) bool { return count(rs, byRita("ls-refs")) >= 1 })
	if count(more, func(r *gitv1.GitAccess) bool { return r.GetPrincipalId() != ids["rita"] }) != 0 {
		t.Fatalf("resumed: %s", show(more))
	}

	// SSH: the v0 session is one record, with the client's version string.
	needSSH(t)
	key := c.SSHKey("sam", "acme", "read", "")
	g.ssh(key).run(t.TempDir(), "-c", "protocol.version=0", "clone", "-q", c.SSHURL(0, "acme/api"), ".")
	ssh := org.until(func(rs []*gitv1.GitAccess) bool {
		return count(rs, func(r *gitv1.GitAccess) bool { return r.GetTransport() == "ssh" }) >= 1
	})
	for _, r := range ssh {
		if r.GetTransport() != "ssh" {
			continue
		}
		if r.GetKind() != "clone" || r.GetWants() == 0 || r.GetAuthMethod() != "ssh_key" || !strings.HasPrefix(r.GetUserAgent(), "SSH-2.0-") ||
			r.GetBytesIn() == 0 || r.GetBytesOut() == 0 {
			t.Fatalf("SSH record %s (%q)", show([]*gitv1.GitAccess{r}), r.GetUserAgent())
		}
	}

	// Who may stream: org admins and site admins only; a repository's readers may not.
	repoScope := &gitv1.StreamGitAccessRequest_Repository{Repository: &gitv1.Repository{Repo: &gitv1.Repository_Path{Path: "acme/api"}}}
	code(t, streamAccessErr(bearer(tctx(t), rita), ev, &gitv1.StreamGitAccessRequest{Scope: repoScope}), codes.PermissionDenied)
	code(t, streamAccessErr(bearer(tctx(t), alice), ev, &gitv1.StreamGitAccessRequest{Scope: repoScope}), codes.PermissionDenied)
	code(t, streamAccessErr(bearer(tctx(t), gus), ev, &gitv1.StreamGitAccessRequest{Scope: repoScope}), codes.NotFound)
	code(t, streamAccessErr(bearer(tctx(t), rita), ev, &gitv1.StreamGitAccessRequest{Scope: &gitv1.StreamGitAccessRequest_Org{Org: "acme"}}), codes.NotFound)
	code(t, streamAccessErr(tctx(t), ev, &gitv1.StreamGitAccessRequest{Scope: &gitv1.StreamGitAccessRequest_Org{Org: "acme"}}), codes.Unauthenticated)
	code(t, streamAccessErr(bearer(tctx(t), olga), ev, &gitv1.StreamGitAccessRequest{}), codes.PermissionDenied)
	repo := openAccess(bearer(tctx(t), olga), t, ev, &gitv1.StreamGitAccessRequest{Scope: repoScope})
	if rs := repo.until(func(rs []*gitv1.GitAccess) bool { return len(rs) >= len(got) }); count(rs, func(r *gitv1.GitAccess) bool { return r.GetRepositoryId() != api }) != 0 {
		t.Fatalf("repo stream: %s", show(rs))
	}

	// Lists: newest first, filtered and paged, with the stream's rules.
	list := func(token string, req *gitv1.ListGitAccessRequest) (*gitv1.ListGitAccessResponse, error) {
		return ev.ListGitAccess(bearer(tctx(t), token), req)
	}
	lr, err := list(root, &gitv1.ListGitAccessRequest{PrincipalId: ids["rita"], Outcome: "ok", PageSize: 2})
	if err != nil || len(lr.GetRecords()) != 2 || lr.GetNextPageToken() == "" || lr.GetRecords()[0].GetId() <= lr.GetRecords()[1].GetId() {
		t.Fatalf("list page 1: %v %v", lr, err)
	}
	seen, token := 0, ""
	for {
		lr, err := list(root, &gitv1.ListGitAccessRequest{PrincipalId: ids["rita"], Outcome: "ok", PageSize: 2, PageToken: token})
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range lr.GetRecords() {
			if r.GetPrincipalId() != ids["rita"] || r.GetOutcome() != "ok" {
				t.Fatalf("filtered list: %s", show(lr.GetRecords()))
			}
		}
		seen += len(lr.GetRecords())
		if token = lr.GetNextPageToken(); token == "" {
			break
		}
	}
	if want := count(everything, func(r *gitv1.GitAccess) bool { return r.GetPrincipalId() == ids["rita"] }) + count(more, byRita("ls-refs")); seen < want {
		t.Fatalf("listed %d of rita's records, streamed at least %d", seen, want)
	}
	lr, err = list(olga, &gitv1.ListGitAccessRequest{Scope: &gitv1.ListGitAccessRequest_Org{Org: "acme"}, Outcome: "refused"})
	if err != nil || len(lr.GetRecords()) != 2 {
		t.Fatalf("acme's refusals: %v %v", show(lr.GetRecords()), err)
	}
	_, err = list(rita, &gitv1.ListGitAccessRequest{Scope: &gitv1.ListGitAccessRequest_Repository{Repository: repoScope.Repository}})
	code(t, err, codes.PermissionDenied)
	_, err = list(olga, &gitv1.ListGitAccessRequest{})
	code(t, err, codes.PermissionDenied)
	_, err = list(root, &gitv1.ListGitAccessRequest{PageToken: "!!"})
	code(t, err, codes.InvalidArgument)

	// Retention passed a cursor: OUT_OF_RANGE, and an empty cursor starts after what was pruned.
	if _, err := c.DB.Super.Exec(tctx(t), `UPDATE git_access_pruned SET xid = pg_current_xact_id()`); err != nil {
		t.Fatal(err)
	}
	code(t, streamAccessErr(bearer(tctx(t), root), ev, &gitv1.StreamGitAccessRequest{Cursor: cursor}), codes.OutOfRange)
	fresh := openAccess(bearer(tctx(t), root), t, ev, &gitv1.StreamGitAccessRequest{})
	fresh.quiet(1500 * time.Millisecond)
}

// M5.E2: an anonymous probe of a private repo over HTTP, a challenge git never follows with
// credentials, is recorded once the hold passes, as reason anonymous; the challenge ahead of
// an authenticated clone is git's retry and is not.
func TestGitAccessAnonymousProbe(t *testing.T) {
	c := New(t, Options{Nodes: 3, Routers: 1, Env: []string{"GITDB_GIT_ACCESS_CHALLENGE_HOLD=1s"}})
	api := int64(c.Seed("acme/api", false))
	alice := c.Token("alice", "acme", "write")
	rita := c.Token("rita", "acme", "read")
	olga := c.Token("olga", "acme", "admin")
	g := newGitClient(t)
	src := t.TempDir()
	g.run(src, "init", "-q")
	g.commit(src, "a", "1")
	g.run(src, "push", "-q", c.RepoURL(0, "acme/api", alice), "main")
	g.run(t.TempDir(), "clone", "-q", c.RepoURL(0, "acme/api", rita), ".")
	ev := gitv1.NewEventServiceClient(c.APIConn(0))
	org := openAccess(bearer(tctx(t), olga), t, ev, &gitv1.StreamGitAccessRequest{Scope: &gitv1.StreamGitAccessRequest_Org{Org: "acme"}})

	for range 2 {
		if out, err := g.try(t.TempDir(), "ls-remote", c.RepoURL(0, "acme/api", "")); err == nil {
			t.Fatalf("anonymous ls-remote of a private repo: %s", out)
		}
	}
	anonymous := func(r *gitv1.GitAccess) bool { return r.GetReason() == "anonymous" }
	// The two probes are one record when the second came inside the first's hold, as it
	// usually does; under load they may be two.
	challenges := func(rs []*gitv1.GitAccess) int {
		n := 0
		for _, r := range rs {
			if anonymous(r) {
				var k int
				if _, err := fmt.Sscanf(r.GetDetail(), "challenges: %d", &k); err != nil {
					t.Fatalf("probe detail %q", r.GetDetail())
				}
				n += k
			}
		}
		return n
	}
	got := org.until(func(rs []*gitv1.GitAccess) bool { return challenges(rs) >= 2 })
	for _, r := range got {
		if anonymous(r) && (r.GetKind() != "auth" || r.GetOutcome() != "refused" || r.GetPrincipalId() != 0 || r.GetRepositoryId() != api ||
			r.GetTransport() != "http" || r.GetService() != "upload-pack" || r.GetClientIp() != "127.0.0.1") {
			t.Fatalf("probe record %s", show([]*gitv1.GitAccess{r}))
		}
	}
	// The push's and the clone's challenges were followed by credentials: they aren't probes.
	org.quiet(2500 * time.Millisecond)
	if n := challenges(got); n != 2 {
		t.Fatalf("%d anonymous challenges recorded: %s", n, show(got))
	}
}
