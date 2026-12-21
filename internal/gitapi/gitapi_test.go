package gitapi

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"

	gitv1 "github.com/hyperspike/gitdb/api/gen/gitdb/git/v1"
	"github.com/hyperspike/gitdb/internal/gitexec"
	"github.com/hyperspike/gitdb/internal/keys"
	"github.com/hyperspike/gitdb/internal/transport"
)

// fakeRepos pins one directory at a fixed generation.
type fakeRepos struct {
	dir string
	gen transport.Generation
}

func (f *fakeRepos) Pin(_ context.Context, repo transport.RepoID, atLeast transport.Generation, fn func(string, transport.Generation) error) error {
	if repo != 7 {
		return transport.ErrRepoNotFound
	}
	if atLeast > f.gen {
		return transport.ErrConflict
	}
	return fn(f.dir, f.gen)
}

// fixture is a repo with some history, served over an in-memory gRPC connection.
type fixture struct {
	t    *testing.T
	work string
	conn *grpc.ClientConn
	ctx  context.Context
	ids  map[string]string // commit ids by label
	// scratchDir is the server's ScratchDir.
	scratchDir string
	// bare, when set, is served instead of work's .git: a bare repo, as a replica is.
	bare string
	// signer, bestEffort and onUnsigned are the server's signing settings (M6.G1).
	signer     keys.Signer
	bestEffort bool
	onUnsigned func()
	// config, when set, adjusts the server's Config before New (mirrors, M6.X1).
	config func(*Config)
}

// clientGit is git as a client, for building the fixture.
var clientGit *gitexec.Runner

func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	if dir == "" {
		t.Fatal("git: no directory: git would run in the source tree")
	}
	if clientGit == nil {
		r, err := gitexec.New(context.Background(), gitexec.Options{Home: t.TempDir(), Client: true})
		if err != nil {
			t.Skip("no git:", err)
		}
		clientGit = r
	}
	full := append([]string{"-c", "user.name=Ada", "-c", "user.email=ada@example.com", "-c", "core.hooksPath=/dev/null"}, args...)
	if args[0] == "commit" {
		full = append(full, "--date=1700000000 +0100")
	}
	var out, stderr bytes.Buffer
	if err := clientGit.Run(context.Background(), gitexec.Cmd{Dir: dir, Args: full, Stdout: &out, Stderr: &stderr}); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, stderr.String())
	}
	return strings.TrimSpace(out.String())
}

func write(t *testing.T, dir, name, content string) {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func newFixture(t *testing.T) *fixture {
	work := t.TempDir()
	f := &fixture{t: t, work: work, ids: map[string]string{}, scratchDir: filepath.Join(t.TempDir(), "scratch")}
	git(t, work, "init", "-q", "--initial-branch=main", ".")
	write(t, work, "README.md", "hello\n")
	write(t, work, "src/main.go", "package main\n\nfunc main() {}\n")
	git(t, work, "add", "-A")
	git(t, work, "commit", "-q", "-m", "first\n\nSigned-off-by: Ada <ada@example.com>")
	f.ids["first"] = git(t, work, "rev-parse", "HEAD")
	write(t, work, "src/main.go", "package main\n\nimport \"fmt\"\n\nfunc main() { fmt.Println(1) }\n")
	write(t, work, "bin.dat", "a\x00b")
	git(t, work, "add", "-A")
	git(t, work, "commit", "-q", "-m", "second")
	f.ids["second"] = git(t, work, "rev-parse", "HEAD")
	git(t, work, "tag", "-a", "v1", "-m", "release one")
	git(t, work, "mv", "README.md", "DOCS.md")
	git(t, work, "commit", "-q", "-m", "rename")
	f.ids["rename"] = git(t, work, "rev-parse", "HEAD")
	git(t, work, "checkout", "-q", "-b", "feature", f.ids["second"])
	write(t, work, "feature.txt", "x\n")
	git(t, work, "add", "-A")
	git(t, work, "commit", "-q", "-m", "feature")
	f.ids["feature"] = git(t, work, "rev-parse", "HEAD")
	git(t, work, "checkout", "-q", "main")
	// A commit no ref reaches.
	git(t, work, "commit", "-q", "--allow-empty", "-m", "orphaned")
	f.ids["orphan"] = git(t, work, "rev-parse", "HEAD")
	git(t, work, "reset", "-q", "--hard", f.ids["rename"])
	f.serve()
	return f
}

// serve starts the API over f.work's repository, at generation 5, as repo 7.
func (f *fixture) serve() {
	t, work := f.t, f.work
	ctx := context.Background()
	runner, err := gitexec.New(ctx, gitexec.Options{Home: t.TempDir()})
	if err != nil {
		t.Skip("git too old for the node:", err)
	}
	dir := filepath.Join(work, ".git")
	if f.bare != "" {
		dir = f.bare
	}
	cfg := Config{Repos: &fakeRepos{dir: dir, gen: 5}, Git: runner, ArchiveDir: t.TempDir(),
		ScratchDir: f.scratchDir, Signer: f.signer, SigningBestEffort: f.bestEffort, OnUnsigned: f.onUnsigned}
	if f.config != nil {
		f.config(&cfg)
	}
	s, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	lis := bufconn.Listen(1 << 20)
	g := grpc.NewServer()
	s.Register(g)
	go func() { _ = g.Serve(lis) }()
	t.Cleanup(g.Stop)
	f.conn, err = grpc.NewClient("passthrough:///bufnet", grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return lis.DialContext(ctx) }))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.conn.Close() })
	f.ctx = metadata.AppendToOutgoingContext(ctx, MDHead, "refs/heads/main")
}

func hdr() *gitv1.ReadHeader {
	return &gitv1.ReadHeader{Repository: &gitv1.Repository{Repo: &gitv1.Repository_Id{Id: 7}}}
}

func wantCode(t *testing.T, err error, c codes.Code) {
	t.Helper()
	if status.Code(err) != c {
		t.Fatalf("got %v, want %v", err, c)
	}
}

func TestCommits(t *testing.T) {
	f := newFixture(t)
	cl := gitv1.NewCommitServiceClient(f.conn)

	resp, err := cl.GetCommit(f.ctx, &gitv1.GetCommitRequest{Header: hdr(), Revision: "main"})
	if err != nil {
		t.Fatal(err)
	}
	if resp.GetCommit().GetId() != f.ids["rename"] || resp.GetHeader().GetGeneration() != 5 || resp.GetHeader().GetRepositoryId() != 7 {
		t.Fatalf("GetCommit(main) = %v", resp)
	}
	c, err := cl.GetCommit(f.ctx, &gitv1.GetCommitRequest{Header: hdr(), Revision: f.ids["first"]})
	if err != nil {
		t.Fatal(err)
	}
	if string(c.GetCommit().GetSubject()) != "first" || string(c.GetCommit().GetAuthor().GetEmail()) != "ada@example.com" ||
		c.GetCommit().GetAuthor().GetWhen().GetSeconds() != 1700000000 || c.GetCommit().GetAuthor().GetTimezone() != "+0100" ||
		len(c.GetCommit().GetTrailers()) != 1 || string(c.GetCommit().GetTrailers()[0].GetKey()) != "Signed-off-by" {
		t.Fatalf("GetCommit(first) = %v", c)
	}
	for _, rev := range []string{"HEAD", "", "refs/heads/main"} {
		if r, err := cl.GetCommit(f.ctx, &gitv1.GetCommitRequest{Header: hdr(), Revision: rev}); err != nil || r.GetCommit().GetId() != f.ids["rename"] {
			t.Fatalf("GetCommit(%q) = %v, %v", rev, r, err)
		}
	}
	// A tag resolves to its commit.
	if r, err := cl.GetCommit(f.ctx, &gitv1.GetCommitRequest{Header: hdr(), Revision: "v1"}); err != nil || r.GetCommit().GetId() != f.ids["second"] {
		t.Fatalf("GetCommit(v1) = %v, %v", r, err)
	}
	// Expressions, abbreviations and unreachable commits are refused.
	for rev, code := range map[string]codes.Code{
		"main~1": codes.InvalidArgument, "main..feature": codes.InvalidArgument, "-n": codes.InvalidArgument,
		f.ids["first"][:10]: codes.NotFound, f.ids["orphan"]: codes.NotFound, "nope": codes.NotFound,
	} {
		_, err := cl.GetCommit(f.ctx, &gitv1.GetCommitRequest{Header: hdr(), Revision: rev})
		wantCode(t, err, code)
	}
	// A replica behind min_generation, or missing the repo, is unavailable: the router
	// tries another.
	h := hdr()
	h.MinGeneration = 6
	_, err = cl.GetCommit(f.ctx, &gitv1.GetCommitRequest{Header: h, Revision: "main"})
	wantCode(t, err, codes.Unavailable)
	_, err = cl.GetCommit(f.ctx, &gitv1.GetCommitRequest{Header: &gitv1.ReadHeader{Repository: &gitv1.Repository{Repo: &gitv1.Repository_Id{Id: 8}}}, Revision: "main"})
	wantCode(t, err, codes.Unavailable)

	gs, err := cl.GetCommits(f.ctx, &gitv1.GetCommitsRequest{Header: hdr(), Revisions: []string{"feature", "nope", "main"}})
	if err != nil || len(gs.GetCommits()) != 2 || gs.GetCommits()[0].GetId() != f.ids["feature"] {
		t.Fatalf("GetCommits = %v, %v", gs, err)
	}

	// ListCommits pages.
	var all []string
	page := &gitv1.Page{Size: 1}
	for {
		lr, err := cl.ListCommits(f.ctx, &gitv1.ListCommitsRequest{Header: hdr(), Filter: &gitv1.CommitFilter{Revision: "main"}, Page: page})
		if err != nil {
			t.Fatal(err)
		}
		for _, c := range lr.GetCommits() {
			all = append(all, c.GetId())
		}
		if lr.GetNextPageToken() == "" {
			break
		}
		page = &gitv1.Page{Size: 1, Token: lr.GetNextPageToken()}
	}
	if want := []string{f.ids["rename"], f.ids["second"], f.ids["first"]}; strings.Join(all, ",") != strings.Join(want, ",") {
		t.Fatalf("ListCommits = %v, want %v", all, want)
	}
	lr, err := cl.ListCommits(f.ctx, &gitv1.ListCommitsRequest{Header: hdr(), Filter: &gitv1.CommitFilter{Revision: "main", Paths: [][]byte{[]byte("src")}}})
	if err != nil || len(lr.GetCommits()) != 2 {
		t.Fatalf("ListCommits(src) = %v, %v", lr, err)
	}
	lr, err = cl.ListCommits(f.ctx, &gitv1.ListCommitsRequest{Header: hdr(), Filter: &gitv1.CommitFilter{Revision: "feature", Exclude: []string{"main"}}})
	if err != nil || len(lr.GetCommits()) != 1 || lr.GetCommits()[0].GetId() != f.ids["feature"] {
		t.Fatalf("ListCommits(main..feature) = %v, %v", lr, err)
	}
	// A forged token naming an unreachable commit reads nothing.
	forged := pageToken{Gen: 5, IDs: []string{f.ids["orphan"]}}.encode()
	_, err = cl.ListCommits(f.ctx, &gitv1.ListCommitsRequest{Header: hdr(), Page: &gitv1.Page{Token: forged}})
	wantCode(t, err, codes.NotFound)

	cc, err := cl.CountCommits(f.ctx, &gitv1.CountCommitsRequest{Header: hdr(), Filter: &gitv1.CommitFilter{Revision: "main"}})
	if err != nil || cc.GetCount() != 3 || cc.GetTruncated() {
		t.Fatalf("CountCommits = %v, %v", cc, err)
	}
	ia, err := cl.IsAncestor(f.ctx, &gitv1.IsAncestorRequest{Header: hdr(), Ancestor: f.ids["first"], Descendant: "feature"})
	if err != nil || !ia.GetAncestor() {
		t.Fatalf("IsAncestor = %v, %v", ia, err)
	}
	ia, err = cl.IsAncestor(f.ctx, &gitv1.IsAncestorRequest{Header: hdr(), Ancestor: "feature", Descendant: "main"})
	if err != nil || ia.GetAncestor() {
		t.Fatalf("IsAncestor(feature, main) = %v, %v", ia, err)
	}
	mb, err := cl.MergeBase(f.ctx, &gitv1.MergeBaseRequest{Header: hdr(), Revisions: []string{"main", "feature"}})
	if err != nil || mb.GetId() != f.ids["second"] {
		t.Fatalf("MergeBase = %v, %v", mb, err)
	}
	lc, err := cl.LastCommitForPaths(f.ctx, &gitv1.LastCommitForPathsRequest{Header: hdr(), Revision: "main",
		Paths: [][]byte{[]byte("DOCS.md"), []byte("src"), []byte("bin.dat"), []byte("missing")}})
	if err != nil || lc.GetTruncated() || len(lc.GetCommits()) != 3 {
		t.Fatalf("LastCommitForPaths = %v, %v", lc, err)
	}
	want := map[string]string{"DOCS.md": f.ids["rename"], "src": f.ids["second"], "bin.dat": f.ids["second"]}
	for _, pc := range lc.GetCommits() {
		if want[string(pc.GetPath())] != pc.GetCommit().GetId() {
			t.Fatalf("last commit of %s = %s", pc.GetPath(), pc.GetCommit().GetId())
		}
	}
	tag, err := cl.GetTag(f.ctx, &gitv1.GetTagRequest{Header: hdr(), Name: "v1"})
	if err != nil || !tag.GetAnnotated() || strings.TrimSpace(string(tag.GetMessage())) != "release one" || tag.GetTargetId() != f.ids["second"] || tag.GetCommit() == nil {
		t.Fatalf("GetTag = %v, %v", tag, err)
	}
}

func TestTreesAndBlobs(t *testing.T) {
	f := newFixture(t)
	tc := gitv1.NewTreeServiceClient(f.conn)
	te, err := tc.GetTreeEntries(f.ctx, &gitv1.GetTreeEntriesRequest{Header: hdr(), Revision: "main"})
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range te.GetEntries() {
		names = append(names, string(e.GetPath()))
	}
	if strings.Join(names, ",") != "src,DOCS.md,bin.dat" {
		t.Fatalf("root entries = %v", names)
	}
	te, err = tc.GetTreeEntries(f.ctx, &gitv1.GetTreeEntriesRequest{Header: hdr(), Revision: "main", Path: []byte("src")})
	if err != nil || len(te.GetEntries()) != 1 || string(te.GetEntries()[0].GetPath()) != "src/main.go" || te.GetEntries()[0].GetSize() == 0 {
		t.Fatalf("src entries = %v, %v", te, err)
	}
	te, err = tc.GetTreeEntries(f.ctx, &gitv1.GetTreeEntriesRequest{Header: hdr(), Revision: "main", Recursive: true, Page: &gitv1.Page{Size: 2}})
	if err != nil || len(te.GetEntries()) != 2 || te.GetNextPageToken() == "" {
		t.Fatalf("recursive page 1 = %v, %v", te, err)
	}
	te, err = tc.GetTreeEntries(f.ctx, &gitv1.GetTreeEntriesRequest{Header: hdr(), Page: &gitv1.Page{Size: 2, Token: te.GetNextPageToken()}, Recursive: true})
	if err != nil || len(te.GetEntries()) != 1 || te.GetNextPageToken() != "" {
		t.Fatalf("recursive page 2 = %v, %v", te, err)
	}
	_, err = tc.GetTreeEntries(f.ctx, &gitv1.GetTreeEntriesRequest{Header: hdr(), Revision: "main", Path: []byte("../etc")})
	wantCode(t, err, codes.InvalidArgument)
	pi, err := tc.GetPathInfo(f.ctx, &gitv1.GetPathInfoRequest{Header: hdr(), Revision: "main", Path: []byte("src/main.go")})
	if err != nil || pi.GetEntry().GetMode() != gitv1.EntryMode_ENTRY_MODE_FILE {
		t.Fatalf("GetPathInfo = %v, %v", pi, err)
	}
	_, err = tc.GetPathInfo(f.ctx, &gitv1.GetPathInfoRequest{Header: hdr(), Revision: "main", Path: []byte("nope")})
	wantCode(t, err, codes.NotFound)

	bc := gitv1.NewBlobServiceClient(f.conn)
	read := func(path string, limit int64) (*gitv1.GetBlobResponse, []byte) {
		st, err := bc.GetBlob(f.ctx, &gitv1.GetBlobRequest{Header: hdr(), Revision: "main", Path: []byte(path), Limit: limit})
		if err != nil {
			t.Fatal(err)
		}
		var first *gitv1.GetBlobResponse
		var data []byte
		for {
			m, err := st.Recv()
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				t.Fatal(err)
			}
			if first == nil {
				first = m
			}
			data = append(data, m.GetData()...)
		}
		return first, data
	}
	m, data := read("src/main.go", 0)
	if !bytes.Contains(data, []byte("fmt.Println")) || m.GetInfo().GetBinary() || m.GetTruncated() {
		t.Fatalf("GetBlob = %v %q", m, data)
	}
	m, data = read("src/main.go", 4)
	if string(data) != "pack" || !m.GetTruncated() {
		t.Fatalf("GetBlob(limit 4) = %v %q", m, data)
	}
	if m, _ = read("bin.dat", 0); !m.GetInfo().GetBinary() {
		t.Fatalf("bin.dat not binary: %v", m)
	}
	bs, err := bc.GetBlobs(f.ctx, &gitv1.GetBlobsRequest{Header: hdr(), Revision: "main", Paths: [][]byte{[]byte("DOCS.md"), []byte("src"), []byte("src/main.go")}, Limit: 3})
	if err != nil || len(bs.GetBlobs()) != 2 || string(bs.GetBlobs()[0].GetData()) != "hel" || !bs.GetBlobs()[0].GetTruncated() {
		t.Fatalf("GetBlobs = %v, %v", bs, err)
	}
}

func TestDiffBlameArchive(t *testing.T) {
	f := newFixture(t)
	dc := gitv1.NewDiffServiceClient(f.conn)
	st, err := dc.CommitDiff(f.ctx, &gitv1.CommitDiffRequest{Header: hdr(), Revision: f.ids["second"]})
	if err != nil {
		t.Fatal(err)
	}
	var files []*gitv1.FileDiff
	for {
		m, err := st.Recv()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		files = append(files, m.GetFiles()...)
	}
	if len(files) != 2 || !files[0].GetBinary() || files[1].GetAdditions() != 3 || !bytes.HasPrefix(files[1].GetPatch(), []byte("@@")) {
		t.Fatalf("CommitDiff = %v", files)
	}
	fl, err := dc.FileList(f.ctx, &gitv1.FileListRequest{Header: hdr(), Base: "second", Head: "main"})
	if err == nil {
		t.Fatalf("FileList with a bad revision succeeded: %v", fl)
	}
	fl, err = dc.FileList(f.ctx, &gitv1.FileListRequest{Header: hdr(), Base: "v1", Head: "main"})
	if err != nil || len(fl.GetFiles()) != 1 || fl.GetFiles()[0].GetStatus() != gitv1.FileStatus_FILE_STATUS_RENAMED ||
		string(fl.GetFiles()[0].GetOldPath()) != "README.md" || string(fl.GetFiles()[0].GetNewPath()) != "DOCS.md" {
		t.Fatalf("FileList = %v, %v", fl, err)
	}
	ds, err := dc.DiffStats(f.ctx, &gitv1.DiffStatsRequest{Header: hdr(), Base: "main", Head: "feature", MergeBase: true})
	if err != nil || len(ds.GetFiles()) != 1 || ds.GetAdditions() != 1 || ds.GetBaseId() != f.ids["second"] {
		t.Fatalf("DiffStats = %v, %v", ds, err)
	}
	rp, err := dc.RawPatch(f.ctx, &gitv1.RawPatchRequest{Header: hdr(), Head: f.ids["first"]})
	if err != nil {
		t.Fatal(err)
	}
	m, err := rp.Recv()
	if err != nil || !bytes.Contains(m.GetData(), []byte("Subject: [PATCH] first")) {
		t.Fatalf("RawPatch = %v, %v", m, err)
	}

	bl := gitv1.NewBlameServiceClient(f.conn)
	bst, err := bl.Blame(f.ctx, &gitv1.BlameRequest{Header: hdr(), Revision: "main", Path: []byte("src/main.go")})
	if err != nil {
		t.Fatal(err)
	}
	bm, err := bst.Recv()
	if err != nil {
		t.Fatal(err)
	}
	lines := 0
	for _, r := range bm.GetRanges() {
		lines += int(r.GetCount())
	}
	if lines != 5 || len(bm.GetCommits()) != 2 || bm.GetRanges()[0].GetCommitId() != f.ids["first"] {
		t.Fatalf("Blame = %v", bm)
	}

	ac := gitv1.NewArchiveServiceClient(f.conn)
	get := func() []byte {
		st, err := ac.GetArchive(f.ctx, &gitv1.GetArchiveRequest{Header: hdr(), Revision: "main", Format: gitv1.ArchiveFormat_ARCHIVE_FORMAT_TAR, Prefix: "p/"})
		if err != nil {
			t.Fatal(err)
		}
		var out []byte
		for {
			m, err := st.Recv()
			if errors.Is(err, io.EOF) {
				return out
			}
			if err != nil {
				t.Fatal(err)
			}
			out = append(out, m.GetData()...)
		}
	}
	a1, a2 := get(), get()
	if len(a1) == 0 || !bytes.Equal(a1, a2) || !bytes.Contains(a1, []byte("p/src/main.go")) {
		t.Fatalf("archives differ or lack files: %d %d bytes", len(a1), len(a2))
	}

	rc := gitv1.NewRepositoryServiceClient(f.conn)
	langs, err := rc.Languages(f.ctx, &gitv1.LanguagesRequest{Header: hdr()})
	if err != nil || len(langs.GetLanguages()) != 1 || langs.GetLanguages()[0].GetName() != "Go" {
		t.Fatalf("Languages = %v, %v", langs, err)
	}
	sz, err := rc.Size(f.ctx, &gitv1.SizeRequest{Header: hdr()})
	if err != nil || sz.GetBytes() == 0 {
		t.Fatalf("Size = %v, %v", sz, err)
	}
	_, err = rc.Exists(f.ctx, &gitv1.ExistsRequest{Header: hdr()})
	wantCode(t, err, codes.Unimplemented)
}
