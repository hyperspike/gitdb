package gitapi

import (
	"strings"
	"testing"

	"google.golang.org/grpc/codes"

	gitv1 "github.com/hyperspike/gitdb/api/gen/gitdb/git/v1"
	nodev1 "github.com/hyperspike/gitdb/internal/gen/gitdb/node/v1"
)

// M6.W1 CreateTag: an annotated tag object with the caller as tagger.
func TestCreateTagCompute(t *testing.T) {
	f := newFixture(t)
	tag := func(req *gitv1.CreateTagRequest) (*nodev1.ComputeResult, []byte, error) {
		return f.compute(&nodev1.ComputeHeader{Op: &nodev1.ComputeHeader_CreateTag{CreateTag: req}})
	}
	res, pack, err := tag(&gitv1.CreateTagRequest{Name: "v2", Target: "main", Tagger: ada, Message: []byte("release two")})
	if err != nil {
		t.Fatal(err)
	}
	if res.GetCommitId() != f.ids["rename"] || len(res.GetChanges()) != 1 || res.GetChanges()[0].GetName() != "refs/tags/v2" || len(pack) == 0 {
		t.Fatalf("CreateTag = %v, %d pack bytes", res, len(pack))
	}
	f.land(res, pack)
	obj := git(t, f.work, "cat-file", "-p", "refs/tags/v2")
	if !strings.Contains(obj, "object "+f.ids["rename"]+"\ntype commit\ntag v2\ntagger Ada <ada@example.com> ") || !strings.HasSuffix(obj, "\n\nrelease two") {
		t.Fatalf("tag object:\n%s", obj)
	}
	_, _, err = tag(&gitv1.CreateTagRequest{Name: "refs/tags/v2", Target: "main", Tagger: ada})
	wantCode(t, err, codes.Aborted) // exists
	for _, req := range []*gitv1.CreateTagRequest{
		{Name: "", Target: "main", Tagger: ada},
		{Name: "refs/heads/x", Target: "main", Tagger: ada},
		{Name: "bad..name", Target: "main", Tagger: ada},
		{Name: "v3", Target: "main"},
		{Name: "v3", Target: "main", Tagger: ada, Message: []byte("a\x00b")},
	} {
		_, _, err := tag(req)
		wantCode(t, err, codes.InvalidArgument)
	}
	_, _, err = tag(&gitv1.CreateTagRequest{Name: "v3", Target: f.ids["orphan"], Tagger: ada})
	wantCode(t, err, codes.NotFound)
}

// M6.W1 ApplyPatch: a format-patch series onto a branch, one commit per patch, keeping
// authors and messages; 3-way when the context moved; conflicts reported as merges report
// them.
func TestApplyPatchCompute(t *testing.T) {
	f := newFixture(t)
	lines := func(edit map[int]string) string {
		var b strings.Builder
		for i := 1; i <= 10; i++ {
			l := "line " + string(rune('0'+i%10))
			if e, ok := edit[i]; ok {
				l = e
			}
			b.WriteString(l + "\n")
		}
		return b.String()
	}
	write(t, f.work, "ten.txt", lines(nil))
	git(t, f.work, "add", "-A")
	git(t, f.work, "commit", "-q", "-m", "ten lines")
	base := git(t, f.work, "rev-parse", "HEAD")

	// The series, written elsewhere: line 6 changed, then a new file with a body.
	other := t.TempDir()
	git(t, other, "clone", "-q", f.work, ".")
	write(t, other, "ten.txt", lines(map[int]string{6: "line six"}))
	git(t, other, "-c", "user.name=Bea", "-c", "user.email=bea@example.com", "commit", "-q", "-am", "change line six")
	write(t, other, "new.txt", "new\n")
	git(t, other, "add", "-A")
	git(t, other, "-c", "user.name=Bea", "-c", "user.email=bea@example.com", "commit", "-q", "-m", "add new.txt", "-m", "With a body.")
	series := git(t, other, "format-patch", "--stdout", "HEAD~2..HEAD") + "\n"

	apply := func(h *gitv1.ApplyPatchHeader, mbox string) (*nodev1.ComputeResult, []byte, error) {
		if h.Committer == nil {
			h.Committer = bob
		}
		return f.compute(&nodev1.ComputeHeader{Op: &nodev1.ComputeHeader_ApplyPatch{ApplyPatch: h}}, mbox)
	}

	// Onto main where line 3 changed since: the patch's context moved, so plain apply fails
	// and the 3-way merge applies it.
	write(t, f.work, "ten.txt", lines(map[int]string{3: "line three"}))
	git(t, f.work, "commit", "-q", "-am", "change line three")
	tip := git(t, f.work, "rev-parse", "HEAD")
	res, pack, err := apply(&gitv1.ApplyPatchHeader{Branch: "main", ExpectedTarget: tip}, series)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.GetCommitIds()) != 2 || res.GetCommitId() != res.GetCommitIds()[1] || len(res.GetChanges()) != 1 {
		t.Fatalf("ApplyPatch = %v", res)
	}
	f.land(res, pack)
	if got := git(t, f.work, "show", "main:ten.txt"); got != strings.TrimSuffix(lines(map[int]string{3: "line three", 6: "line six"}), "\n") {
		t.Fatalf("ten.txt after the series:\n%s", got)
	}
	if got := git(t, f.work, "log", "--format=%an <%ae>|%cn|%s|%b", "-2", "main"); got != "Bea <bea@example.com>|Bob|add new.txt|With a body.\n\nBea <bea@example.com>|Bob|change line six|" {
		t.Fatalf("the series' commits:\n%s", got)
	}
	if got := git(t, f.work, "rev-parse", "main~2"); got != tip {
		t.Fatalf("main~2 = %s, want %s", got, tip)
	}

	// Onto a new branch at base, where line 6 changed differently: a conflict.
	git(t, f.work, "reset", "-q", "--hard") // land moved main under the checkout
	git(t, f.work, "checkout", "-q", "-b", "clash", base)
	write(t, f.work, "ten.txt", lines(map[int]string{6: "line 6!"}))
	git(t, f.work, "commit", "-q", "-am", "clash")
	clash := git(t, f.work, "rev-parse", "HEAD")
	git(t, f.work, "checkout", "-q", "main")
	res, pack, err = apply(&gitv1.ApplyPatchHeader{Branch: "clash", ExpectedTarget: clash}, series)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.GetChanges()) != 0 || len(pack) != 0 || len(res.GetConflicts()) != 1 {
		t.Fatalf("a conflicting patch = %v", res)
	}
	if c := res.GetConflicts()[0]; string(c.GetPath()) != "ten.txt" || c.GetType() != gitv1.Conflict_TYPE_CONTENT ||
		!strings.Contains(string(c.GetMessage()), "patch 1 (change line six)") {
		t.Fatalf("conflict = %v", c)
	}

	// A new branch at a start point.
	res, _, err = apply(&gitv1.ApplyPatchHeader{Branch: "fresh", StartPoint: base}, series)
	if err != nil || len(res.GetCommitIds()) != 2 || res.GetChanges()[0].GetOldTarget() != "" {
		t.Fatalf("onto a new branch = %v, %v", res, err)
	}

	main := git(t, f.work, "rev-parse", "main")
	for _, c := range []struct {
		mbox string
		code codes.Code
	}{
		{"", codes.InvalidArgument},
		{"not a patch at all\n", codes.InvalidArgument},
		{"From 0000000000000000000000000000000000000000 Mon Sep 17 00:00:00 2001\nFrom: Bea <bea@example.com>\nDate: Mon, 21 Dec 2026 10:00:00 +0000\nSubject: [PATCH] nothing\n\njust words\n", codes.FailedPrecondition},
	} {
		_, _, err := apply(&gitv1.ApplyPatchHeader{Branch: "main", ExpectedTarget: main}, c.mbox)
		wantCode(t, err, c.code)
	}
	_, _, err = apply(&gitv1.ApplyPatchHeader{Branch: "main", ExpectedTarget: main, Committer: &gitv1.Signature{}}, series)
	wantCode(t, err, codes.InvalidArgument)
}
