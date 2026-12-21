package gitapi

import (
	"bytes"
	"slices"
	"strings"
	"testing"

	"google.golang.org/grpc/codes"

	gitv1 "github.com/hyperspike/gitdb/api/gen/gitdb/git/v1"
	"github.com/hyperspike/gitdb/internal/gitexec"
)

func TestListTags(t *testing.T) {
	f := newFixture(t)
	git(t, f.work, "tag", "a-light", f.ids["first"])
	git(t, f.work, "tag", "-a", "v2", f.ids["rename"], "-m", "release two")
	git(t, f.work, "tag", "-a", "v2-nested", "v2", "-m", "a tag of a tag")
	// An old tag, dated 2020 (git tag would date it now).
	var id bytes.Buffer
	obj := "object " + f.ids["first"] + "\ntype commit\ntag 0-old\ntagger Ada <ada@example.com> 1600000000 +0000\n\nold\n"
	if err := clientGit.Run(f.ctx, gitexec.Cmd{Dir: f.work, Args: []string{"mktag"}, Stdin: strings.NewReader(obj), Stdout: &id}); err != nil {
		t.Fatal(err)
	}
	git(t, f.work, "update-ref", "refs/tags/0-old", strings.TrimSpace(id.String()))
	f.serve()
	cl := gitv1.NewCommitServiceClient(f.conn)
	list := func(order, contains string, size int32) []*gitv1.Tag {
		t.Helper()
		var out []*gitv1.Tag
		tok := ""
		for range 10 {
			r, err := cl.ListTags(f.ctx, &gitv1.ListTagsRequest{Header: hdr(), Order: order, Contains: contains, Page: &gitv1.Page{Size: size, Token: tok}})
			if err != nil {
				t.Fatal(err)
			}
			out = append(out, r.GetTags()...)
			if tok = r.GetNextPageToken(); tok == "" {
				return out
			}
		}
		t.Fatal("paging didn't end")
		return nil
	}
	names := func(ts []*gitv1.Tag) (n []string) {
		for _, x := range ts {
			n = append(n, x.GetName())
		}
		return n
	}
	all := list("", "", 0)
	if want := []string{"refs/tags/0-old", "refs/tags/a-light", "refs/tags/v1", "refs/tags/v2", "refs/tags/v2-nested"}; !slices.Equal(names(all), want) {
		t.Fatalf("by name = %v", names(all))
	}
	if got := names(list("name", "", 1)); !slices.Equal(got, names(all)) {
		t.Fatalf("by name, a page at a time = %v", got)
	}
	by := map[string]*gitv1.Tag{}
	for _, x := range all {
		by[x.GetName()] = x
	}
	if l := by["refs/tags/a-light"]; l.GetAnnotated() || l.GetTargetId() != f.ids["first"] || l.GetCommit().GetId() != f.ids["first"] || l.GetCreated().GetSeconds() != l.GetCommit().GetCommitter().GetWhen().GetSeconds() {
		t.Fatalf("lightweight tag = %v", l)
	}
	if n := by["refs/tags/v2-nested"]; !n.GetAnnotated() || n.GetTargetId() != f.ids["rename"] || n.GetTargetType() != gitv1.ObjectType_OBJECT_TYPE_COMMIT ||
		string(n.GetMessage()) != "a tag of a tag\n" || string(n.GetTagger().GetEmail()) != "ada@example.com" {
		t.Fatalf("nested tag = %v", n)
	}

	// Newest first (a lightweight tag by its commit's committer date), ties by name.
	for _, size := range []int32{0, 1, 3} {
		c := list("created", "", size)
		if len(c) != 5 || c[4].GetName() != "refs/tags/0-old" || c[4].GetCreated().GetSeconds() != 1600000000 {
			t.Fatalf("by date (pages of %d) = %v", size, names(c))
		}
		for i := 1; i < len(c); i++ {
			a, b := c[i-1], c[i]
			if a.GetCreated().GetSeconds() < b.GetCreated().GetSeconds() ||
				a.GetCreated().GetSeconds() == b.GetCreated().GetSeconds() && a.GetName() > b.GetName() {
				t.Fatalf("by date (pages of %d): %s before %s", size, a.GetName(), b.GetName())
			}
		}
	}
	if got := names(list("created", "v2", 1)); len(got) != 2 || !slices.Contains(got, "refs/tags/v2") || !slices.Contains(got, "refs/tags/v2-nested") {
		t.Fatalf("contains v2 = %v", got)
	}

	_, err := cl.ListTags(f.ctx, &gitv1.ListTagsRequest{Header: hdr(), Order: "semver"})
	wantCode(t, err, codes.InvalidArgument)
	r, err := cl.ListTags(f.ctx, &gitv1.ListTagsRequest{Header: hdr(), Page: &gitv1.Page{Size: 1}})
	if err != nil {
		t.Fatal(err)
	}
	_, err = cl.ListTags(f.ctx, &gitv1.ListTagsRequest{Header: hdr(), Order: "created", Page: &gitv1.Page{Token: r.GetNextPageToken()}})
	wantCode(t, err, codes.InvalidArgument) // a token is for the order it was made in
}
