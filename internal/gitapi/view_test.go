package gitapi

import (
	"testing"

	"google.golang.org/grpc/codes"

	gitv1 "github.com/hyperspike/gitdb/internal/gen/gitdb/git/v1"
)

func entryPaths(es []*gitv1.ViewTreeEntry) []string {
	var out []string
	for _, e := range es {
		out = append(out, string(e.GetEntry().GetPath()))
	}
	return out
}

func TestGetTreeView(t *testing.T) {
	f := newFixture(t)
	cl := gitv1.NewViewServiceClient(f.conn)

	// The repo home: root entries with their last commits, the head commit, the count.
	resp, err := cl.GetTreeView(f.ctx, &gitv1.GetTreeViewRequest{Header: hdr(), CountCommits: true})
	if err != nil {
		t.Fatal(err)
	}
	if got := entryPaths(resp.GetEntries()); len(got) != 3 || got[0] != "src" || got[1] != "DOCS.md" || got[2] != "bin.dat" {
		t.Fatalf("entries = %v", got)
	}
	want := map[string]string{"src": f.ids["second"], "DOCS.md": f.ids["rename"], "bin.dat": f.ids["second"]}
	for _, e := range resp.GetEntries() {
		if e.GetLastCommitId() != want[string(e.GetEntry().GetPath())] {
			t.Errorf("last commit of %s = %s, want %s", e.GetEntry().GetPath(), e.GetLastCommitId(), want[string(e.GetEntry().GetPath())])
		}
	}
	if resp.GetCommit().GetId() != f.ids["rename"] || resp.GetPathCommitId() != f.ids["rename"] || resp.GetCommitCount() != 3 ||
		resp.GetCommitCountTruncated() || resp.GetTotalEntries() != 3 || resp.GetHeader().GetGeneration() != 5 || resp.GetReadme() != nil {
		t.Fatalf("GetTreeView(root) = %v", resp)
	}
	// Each named commit once: rename and second.
	if len(resp.GetCommits()) != 2 {
		t.Fatalf("commits = %d, want 2", len(resp.GetCommits()))
	}

	// At v1 the root still has README.md.
	resp, err = cl.GetTreeView(f.ctx, &gitv1.GetTreeViewRequest{Header: hdr(), Revision: "v1"})
	if err != nil {
		t.Fatal(err)
	}
	if string(resp.GetReadme().GetPath()) != "README.md" || string(resp.GetReadme().GetData()) != "hello\n" || resp.GetReadme().GetTruncated() {
		t.Fatalf("readme = %v", resp.GetReadme())
	}
	resp, err = cl.GetTreeView(f.ctx, &gitv1.GetTreeViewRequest{Header: hdr(), Revision: "v1", ReadmeLimit: 2, SkipLastCommits: true})
	if err != nil {
		t.Fatal(err)
	}
	if string(resp.GetReadme().GetData()) != "he" || !resp.GetReadme().GetTruncated() || resp.GetEntries()[0].GetLastCommitId() != "" {
		t.Fatalf("capped readme, skipped last commits = %v", resp)
	}

	// A subdirectory: its own last commit and count.
	resp, err = cl.GetTreeView(f.ctx, &gitv1.GetTreeViewRequest{Header: hdr(), Path: []byte("src"), CountCommits: true})
	if err != nil {
		t.Fatal(err)
	}
	if got := entryPaths(resp.GetEntries()); len(got) != 1 || got[0] != "src/main.go" || resp.GetPathCommitId() != f.ids["second"] ||
		resp.GetCommitCount() != 2 || resp.GetEntries()[0].GetLastCommitId() != f.ids["second"] {
		t.Fatalf("GetTreeView(src) = %v", resp)
	}

	// Pages: the token pins the commit; the README is found across pages.
	resp, err = cl.GetTreeView(f.ctx, &gitv1.GetTreeViewRequest{Header: hdr(), Revision: "v1", Page: &gitv1.Page{Size: 1}})
	if err != nil {
		t.Fatal(err)
	}
	if got := entryPaths(resp.GetEntries()); len(got) != 1 || got[0] != "src" || resp.GetNextPageToken() == "" || resp.GetReadme() == nil {
		t.Fatalf("page 1 = %v", resp)
	}
	resp, err = cl.GetTreeView(f.ctx, &gitv1.GetTreeViewRequest{Header: hdr(), Page: &gitv1.Page{Size: 1, Token: resp.GetNextPageToken()}})
	if err != nil {
		t.Fatal(err)
	}
	if got := entryPaths(resp.GetEntries()); len(got) != 1 || got[0] != "README.md" || resp.GetCommit().GetId() != f.ids["second"] {
		t.Fatalf("page 2 = %v", resp)
	}

	_, err = cl.GetTreeView(f.ctx, &gitv1.GetTreeViewRequest{Header: hdr(), Path: []byte("bin.dat")})
	wantCode(t, err, codes.InvalidArgument)
	_, err = cl.GetTreeView(f.ctx, &gitv1.GetTreeViewRequest{Header: hdr(), Path: []byte("nope")})
	wantCode(t, err, codes.NotFound)
	_, err = cl.GetTreeView(f.ctx, &gitv1.GetTreeViewRequest{Header: hdr(), Revision: f.ids["orphan"]})
	wantCode(t, err, codes.NotFound)
}

func TestGetBlobView(t *testing.T) {
	f := newFixture(t)
	cl := gitv1.NewViewServiceClient(f.conn)
	resp, err := cl.GetBlobView(f.ctx, &gitv1.GetBlobViewRequest{Header: hdr(), Path: []byte("src/main.go")})
	if err != nil {
		t.Fatal(err)
	}
	if resp.GetLanguage() != "Go" || resp.GetLines() != 5 || resp.GetTruncated() || resp.GetInfo().GetBinary() ||
		resp.GetLastCommit().GetId() != f.ids["second"] || resp.GetCommitId() != f.ids["rename"] || len(resp.GetData()) != int(resp.GetInfo().GetSize()) {
		t.Fatalf("GetBlobView(src/main.go) = %v", resp)
	}
	resp, err = cl.GetBlobView(f.ctx, &gitv1.GetBlobViewRequest{Header: hdr(), Path: []byte("src/main.go"), Limit: 3, SkipLastCommit: true})
	if err != nil {
		t.Fatal(err)
	}
	if string(resp.GetData()) != "pac" || !resp.GetTruncated() || resp.GetLines() != 0 || resp.GetLastCommit() != nil {
		t.Fatalf("capped = %v", resp)
	}
	resp, err = cl.GetBlobView(f.ctx, &gitv1.GetBlobViewRequest{Header: hdr(), Path: []byte("bin.dat")})
	if err != nil {
		t.Fatal(err)
	}
	if !resp.GetInfo().GetBinary() || resp.GetLines() != 0 {
		t.Fatalf("binary = %v", resp)
	}
	_, err = cl.GetBlobView(f.ctx, &gitv1.GetBlobViewRequest{Header: hdr(), Path: []byte("src")})
	wantCode(t, err, codes.InvalidArgument)
	_, err = cl.GetBlobView(f.ctx, &gitv1.GetBlobViewRequest{Header: hdr(), Path: []byte("README.md")})
	wantCode(t, err, codes.NotFound)
}

func TestGetCompareView(t *testing.T) {
	f := newFixture(t)
	cl := gitv1.NewViewServiceClient(f.conn)
	// A pull request of feature into main: against the merge base.
	resp, err := cl.GetCompareView(f.ctx, &gitv1.GetCompareViewRequest{Header: hdr(), Base: "main", Head: "feature", MergeBase: true, CheckMergeable: true})
	if err != nil {
		t.Fatal(err)
	}
	if resp.GetBaseId() != f.ids["rename"] || resp.GetHeadId() != f.ids["feature"] || resp.GetMergeBaseId() != f.ids["second"] ||
		resp.GetAhead() != 1 || resp.GetBehind() != 1 || len(resp.GetCommits()) != 1 || resp.GetCommits()[0].GetId() != f.ids["feature"] ||
		len(resp.GetFiles()) != 1 || string(resp.GetFiles()[0].GetNewPath()) != "feature.txt" || resp.GetAdditions() != 1 ||
		!resp.GetMergeable().GetMergeable() || resp.GetMergeable().GetTreeId() == "" {
		t.Fatalf("GetCompareView(main...feature) = %v", resp)
	}
	// Two dots: base against head directly, which undoes the rename too.
	resp, err = cl.GetCompareView(f.ctx, &gitv1.GetCompareViewRequest{Header: hdr(), Base: "main", Head: "feature", MaxCommits: 1})
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.GetFiles()) != 2 || resp.GetMergeable() != nil || resp.GetCommitsTruncated() {
		t.Fatalf("GetCompareView(main..feature) = %v", resp)
	}
	resp, err = cl.GetCompareView(f.ctx, &gitv1.GetCompareViewRequest{Header: hdr(), Base: f.ids["first"], Head: "main", MaxCommits: 1})
	if err != nil {
		t.Fatal(err)
	}
	if resp.GetAhead() != 2 || len(resp.GetCommits()) != 1 || !resp.GetCommitsTruncated() || resp.GetCommits()[0].GetId() != f.ids["rename"] {
		t.Fatalf("GetCompareView(first..main) = %v", resp)
	}
	_, err = cl.GetCompareView(f.ctx, &gitv1.GetCompareViewRequest{Header: hdr(), Base: "main", Head: "nope"})
	wantCode(t, err, codes.NotFound)
	_, err = cl.GetCompareView(f.ctx, &gitv1.GetCompareViewRequest{Header: hdr(), Base: "main", Head: "feature",
		Options: &gitv1.DiffOptions{IgnoreWhitespace: "most"}})
	wantCode(t, err, codes.InvalidArgument)
}
