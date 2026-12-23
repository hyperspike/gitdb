package gitapi

import (
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	gitv1 "github.com/hyperspike/gitdb/api/gen/gitdb/git/v1"
)

func TestListLFSPointers(t *testing.T) {
	f := newFixture(t)
	pointer := func(c string, size int) string {
		return fmt.Sprintf("version https://git-lfs.github.com/spec/v1\noid sha256:%s\nsize %d\n", strings.Repeat(c, 64), size)
	}
	commit := func(msg string) {
		git(t, f.work, "add", "-A")
		git(t, f.work, "commit", "-q", "-m", msg)
	}
	write(t, f.work, "art/a logo.psd", pointer("a", 10))
	write(t, f.work, "copy.psd", pointer("a", 10)) // the same file twice
	commit("first files")
	write(t, f.work, "art/a logo.psd", pointer("b", 20)) // a is only in history then
	git(t, f.work, "rm", "-q", "copy.psd")
	// What only looks like one.
	write(t, f.work, "notes.md", "A pointer reads\n"+pointer("c", 30))
	write(t, f.work, "long.txt", pointer("c", 30)+strings.Repeat("more\n", 400))
	write(t, f.work, "short.txt", strings.Replace(pointer("c", 30), strings.Repeat("c", 64), "c", 1))
	write(t, f.work, "empty", "")
	commit("replaced")
	git(t, f.work, "checkout", "-q", "-b", "side")
	write(t, f.work, "ext.bin", strings.Replace(pointer("d", 0), "oid", "ext-0-foo sha256:"+strings.Repeat("e", 64)+"\noid", 1))
	commit("an extension's")
	git(t, f.work, "update-ref", "refs/pull/1/head", "side")
	git(t, f.work, "checkout", "-q", "main")
	git(t, f.work, "branch", "-q", "-D", "side") // only a pull request's head has it now
	// And one no ref reaches.
	write(t, f.work, "gone.bin", pointer("f", 5))
	commit("gone")
	git(t, f.work, "reset", "-q", "--hard", "HEAD~1")

	repos := gitv1.NewRepositoryServiceClient(f.conn)
	list := func() ([]string, bool) {
		t.Helper()
		st, err := repos.ListLFSPointers(f.ctx, &gitv1.ListLFSPointersRequest{Header: hdr()})
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		truncated := false
		for first := true; ; first = false {
			m, err := st.Recv()
			if errors.Is(err, io.EOF) {
				slices.Sort(out)
				return out, truncated
			}
			if err != nil {
				t.Fatal(err)
			}
			if first != (m.GetHeader() != nil) {
				t.Error("the header is on the first message only")
			}
			truncated = truncated || m.GetTruncated()
			for _, p := range m.GetPointers() {
				if p.GetOid() != strings.Repeat(p.GetOid()[:1], 64) {
					t.Errorf("oid %s", p.GetOid())
				}
				path := string(p.GetPath())
				if path == "copy.psd" { // either of a's is right
					path = "art/a logo.psd"
				}
				out = append(out, fmt.Sprintf("%s %d %s", p.GetOid()[:1], p.GetSize(), path))
			}
		}
	}
	want := []string{"a 10 art/a logo.psd", "b 20 art/a logo.psd", "d 0 ext.bin"}
	if got, tr := list(); !slices.Equal(got, want) || tr {
		t.Fatalf("pointers = %q (truncated %v), want %q", got, tr, want)
	}

	defer func(n int) { lfsMaxPointers = n }(lfsMaxPointers)
	lfsMaxPointers = 2
	if got, tr := list(); len(got) != 2 || !tr {
		t.Fatalf("capped: %q, truncated %v", got, tr)
	}

	st, err := repos.ListLFSPointers(f.ctx, &gitv1.ListLFSPointersRequest{})
	if err == nil {
		_, err = st.Recv()
	}
	if status.Code(err) != codes.InvalidArgument {
		t.Errorf("without a header: %v", err)
	}
}
