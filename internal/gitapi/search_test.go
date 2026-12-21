package gitapi

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"google.golang.org/grpc/codes"

	gitv1 "github.com/hyperspike/gitdb/api/gen/gitdb/git/v1"
)

// M6.R1: Grep, CheckAttributes and GetBundle.
func TestSearchAttributesBundles(t *testing.T) {
	f := newFixture(t)
	write(t, f.work, ".gitattributes", "*.go linguist-language=Go\nsrc/** -diff\nbin.dat binary\n")
	write(t, f.work, "notes.txt", strings.Repeat("x", 2000)+" needle\nneedle two\nNEEDLE three\n")
	git(t, f.work, "add", "-A")
	git(t, f.work, "commit", "-q", "-m", "attrs and notes")
	tip := git(t, f.work, "rev-parse", "HEAD")
	// check-attr --source refuses to run inside a checkout's .git; replicas are bare.
	f.bare = filepath.Join(t.TempDir(), "bare.git")
	git(t, f.work, "clone", "-q", "--mirror", f.work, f.bare)
	f.serve()
	trees := gitv1.NewTreeServiceClient(f.conn)

	grep := func(req *gitv1.GrepRequest) ([]*gitv1.GrepMatch, bool, string) {
		t.Helper()
		req.Header = hdr()
		st, err := trees.Grep(f.ctx, req)
		if err != nil {
			t.Fatal(err)
		}
		var ms []*gitv1.GrepMatch
		var truncated bool
		var commit string
		for {
			m, err := st.Recv()
			if err == io.EOF {
				break
			}
			if err != nil {
				t.Fatal(err)
			}
			if m.GetCommitId() != "" {
				commit = m.GetCommitId()
			}
			ms = append(ms, m.GetMatches()...)
			truncated = truncated || m.GetTruncated()
		}
		return ms, truncated, commit
	}
	ms, tr, commit := grep(&gitv1.GrepRequest{Revision: "main", Pattern: []byte("needle")})
	if commit != tip || tr || len(ms) != 2 || string(ms[0].GetPath()) != "notes.txt" || ms[0].GetLineNumber() != 1 ||
		ms[0].GetColumn() != 2002 || !ms[0].GetLineTruncated() || len(ms[0].GetLine()) != grepLineMax ||
		ms[1].GetLineNumber() != 2 || string(ms[1].GetLine()) != "needle two" {
		t.Fatalf("grep needle = %v (truncated %v, commit %s)", ms, tr, commit)
	}
	if ms, _, _ := grep(&gitv1.GrepRequest{Revision: "main", Pattern: []byte("needle"), IgnoreCase: true}); len(ms) != 3 {
		t.Fatalf("ignoring case: %v", ms)
	}
	if ms, tr, _ := grep(&gitv1.GrepRequest{Revision: "main", Pattern: []byte("needle"), IgnoreCase: true, MaxMatches: 2}); len(ms) != 2 || !tr {
		t.Fatalf("capped: %v, truncated %v", ms, tr)
	}
	if ms, _, _ := grep(&gitv1.GrepRequest{Revision: "main", Pattern: []byte("func [a-z]+\\("), Paths: [][]byte{[]byte("src")}}); len(ms) != 1 || string(ms[0].GetPath()) != "src/main.go" {
		t.Fatalf("regex under src: %v", ms)
	}
	if ms, _, _ := grep(&gitv1.GrepRequest{Revision: "main", Pattern: []byte("main("), FixedStrings: true}); len(ms) != 1 {
		t.Fatalf("fixed string: %v", ms)
	}
	// bin.dat is "a\0b": binary, so skipped.
	if ms, _, _ := grep(&gitv1.GrepRequest{Revision: "main", Pattern: []byte("b"), Paths: [][]byte{[]byte("bin.dat")}}); len(ms) != 0 {
		t.Fatalf("grep searched a binary file: %v", ms)
	}
	if ms, tr, _ := grep(&gitv1.GrepRequest{Revision: "main", Pattern: []byte("no such text")}); len(ms) != 0 || tr {
		t.Fatalf("no match: %v %v", ms, tr)
	}
	for _, req := range []*gitv1.GrepRequest{
		{Revision: "main"},
		{Revision: "main", Pattern: []byte("a\nb")},
		{Revision: "main", Pattern: []byte("x"), MaxMatches: 10001},
		{Revision: "main", Pattern: []byte("x"), Paths: [][]byte{[]byte("../etc")}},
		{Revision: "main", Pattern: []byte("(")},
	} {
		req.Header = hdr()
		st, err := trees.Grep(f.ctx, req)
		if err == nil {
			_, err = st.Recv()
		}
		wantCode(t, err, codes.InvalidArgument)
	}

	attrs, err := trees.CheckAttributes(f.ctx, &gitv1.CheckAttributesRequest{Header: hdr(), Revision: "main",
		Paths: [][]byte{[]byte("src/main.go"), []byte("DOCS.md"), []byte("bin.dat")}})
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, a := range attrs.GetAttributes() {
		got[string(a.GetPath())+" "+a.GetName()] = a.GetValue()
	}
	if got["src/main.go linguist-language"] != "Go" || got["src/main.go diff"] != "unset" || got["bin.dat binary"] != "set" ||
		got["bin.dat diff"] != "unset" || len(got) != 6 || attrs.GetCommitId() != tip {
		t.Fatalf("all attributes = %v", got)
	}
	named, err := trees.CheckAttributes(f.ctx, &gitv1.CheckAttributesRequest{Header: hdr(), Revision: "main",
		Paths: [][]byte{[]byte("src/main.go"), []byte("DOCS.md")}, Attributes: []string{"diff", "linguist-generated"}})
	if err != nil || len(named.GetAttributes()) != 1 || named.GetAttributes()[0].GetName() != "diff" {
		t.Fatalf("named attributes = %v, %v", named, err)
	}
	// At an older revision, before .gitattributes, nothing applies.
	old, err := trees.CheckAttributes(f.ctx, &gitv1.CheckAttributesRequest{Header: hdr(), Revision: f.ids["first"], Paths: [][]byte{[]byte("src/main.go")}})
	if err != nil || len(old.GetAttributes()) != 0 {
		t.Fatalf("attributes at first = %v, %v", old, err)
	}
	_, err = trees.CheckAttributes(f.ctx, &gitv1.CheckAttributesRequest{Header: hdr(), Revision: "main", Paths: [][]byte{[]byte("a")}, Attributes: []string{"-a"}})
	wantCode(t, err, codes.InvalidArgument)
	_, err = trees.CheckAttributes(f.ctx, &gitv1.CheckAttributesRequest{Header: hdr(), Revision: "main"})
	wantCode(t, err, codes.InvalidArgument)

	// A bundle of the branches and tags clones to the same refs; the second is the cache's.
	archives := gitv1.NewArchiveServiceClient(f.conn)
	bundle := func(prefixes ...string) ([]byte, []*gitv1.Ref) {
		t.Helper()
		st, err := archives.GetBundle(f.ctx, &gitv1.GetBundleRequest{Header: hdr(), Prefixes: prefixes})
		if err != nil {
			t.Fatal(err)
		}
		var data []byte
		var refs []*gitv1.Ref
		for {
			m, err := st.Recv()
			if err == io.EOF {
				break
			}
			if err != nil {
				t.Fatal(err)
			}
			if m.GetHeader() != nil {
				refs = m.GetRefs()
			}
			data = append(data, m.GetData()...)
		}
		return data, refs
	}
	data, refs := bundle()
	if len(refs) != 3 { // main, feature, v1
		t.Fatalf("bundle refs = %v", refs)
	}
	again, _ := bundle()
	if !bytes.Equal(data, again) {
		t.Fatal("the second bundle isn't the cached first")
	}
	p := filepath.Join(t.TempDir(), "repo.bundle")
	if err := os.WriteFile(p, data, 0o600); err != nil {
		t.Fatal(err)
	}
	dst := t.TempDir()
	git(t, dst, "init", "-q", "--bare", ".")
	git(t, dst, "fetch", "-q", p, "refs/*:refs/*")
	if got := git(t, dst, "rev-parse", "refs/heads/main"); got != tip {
		t.Fatalf("main from the bundle = %s, want %s", got, tip)
	}
	git(t, dst, "fsck", "--no-progress")
	if _, refs := bundle("refs/tags/"); len(refs) != 1 || refs[0].GetName() != "refs/tags/v1" {
		t.Fatalf("tags only = %v", refs)
	}
	st, err := archives.GetBundle(f.ctx, &gitv1.GetBundleRequest{Header: hdr(), Prefixes: []string{"refs/nothing/"}})
	if err == nil {
		_, err = st.Recv()
	}
	wantCode(t, err, codes.FailedPrecondition)
	st, err = archives.GetBundle(f.ctx, &gitv1.GetBundleRequest{Header: hdr(), Prefixes: []string{"refs/heads/*"}})
	if err == nil {
		_, err = st.Recv()
	}
	wantCode(t, err, codes.InvalidArgument)
}
