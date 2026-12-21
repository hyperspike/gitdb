//go:build integration

package testcluster

import (
	"io"
	"path/filepath"
	"strings"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	gitv1 "github.com/hyperspike/gitdb/api/gen/gitdb/git/v1"
)

// M6.W1 through the router: CreateTag and ApplyPatch land through the push path, and a
// patch that conflicts comes back with its conflicts.
func TestCreateTagApplyPatch(t *testing.T) {
	c := New(t, Options{Nodes: 3, Routers: 1})
	c.Seed("acme/api", false)
	alice := c.Token("alice", "acme", "write")
	url := c.RepoURL(0, "acme/api", alice)
	g := newGitClient(t)
	src := t.TempDir()
	g.run(src, "init", "-q")
	writeFile(t, filepath.Join(src, "a.txt"), "one\ntwo\nthree\n")
	g.run(src, "add", "-A")
	first := g.commit(src, "first", "1")
	g.run(src, "push", "-q", url, "main")

	conn := c.APIConn(0)
	ops := gitv1.NewOperationServiceClient(conn)
	ctx := bearer(tctx(t), alice)

	tr, err := ops.CreateTag(ctx, &gitv1.CreateTagRequest{Header: wh("acme/api", ""), Name: "v1", Target: "main", Tagger: bot, Message: []byte("one")})
	if err != nil || tr.GetTargetId() != first || tr.GetTagId() == "" || tr.GetHeader().GetGeneration() == 0 {
		t.Fatalf("CreateTag = %v, %v", tr, err)
	}
	g.run(src, "fetch", "-q", url, "--tags")
	if got := g.run(src, "cat-file", "-t", "v1"); got != "tag" {
		t.Fatalf("v1 is a %s", got)
	}
	// Through the router, at the tag's generation.
	lt, err := gitv1.NewCommitServiceClient(conn).ListTags(ctx, &gitv1.ListTagsRequest{Header: byPath("acme/api", tr.GetHeader().GetGeneration()), Order: "created"})
	if err != nil || len(lt.GetTags()) != 1 || lt.GetTags()[0].GetId() != tr.GetTagId() || lt.GetTags()[0].GetCommit().GetId() != first ||
		string(lt.GetTags()[0].GetMessage()) != "one\n" {
		t.Fatalf("ListTags = %v, %v", lt, err)
	}
	_, err = ops.CreateTag(ctx, &gitv1.CreateTagRequest{Header: wh("acme/api", ""), Name: "v1", Target: "main", Tagger: bot})
	code(t, err, codes.Aborted)

	// A series made elsewhere.
	g.run(src, "checkout", "-q", "-b", "topic")
	writeFile(t, filepath.Join(src, "a.txt"), "one\nTWO\nthree\n")
	g.run(src, "-c", "user.name=Bea", "-c", "user.email=bea@example.com", "commit", "-q", "-am", "shout two")
	series := g.run(src, "format-patch", "--stdout", "main..topic") + "\n"
	apply := func(expected string) (*gitv1.ApplyPatchResponse, error) {
		st, err := ops.ApplyPatch(ctx)
		if err != nil {
			return nil, err
		}
		if err := st.Send(&gitv1.ApplyPatchRequest{Msg: &gitv1.ApplyPatchRequest_Header{Header: &gitv1.ApplyPatchHeader{
			Header: wh("acme/api", ""), Branch: "main", ExpectedTarget: expected, Committer: bot}}}); err != nil {
			return nil, err
		}
		if err := st.Send(&gitv1.ApplyPatchRequest{Msg: &gitv1.ApplyPatchRequest_Content{Content: &gitv1.FileContent{Data: []byte(series), Last: true}}}); err != nil && err != io.EOF {
			return nil, err
		}
		return st.CloseAndRecv()
	}
	ar, err := apply(first)
	if err != nil || len(ar.GetCommitIds()) != 1 {
		t.Fatalf("ApplyPatch = %v, %v", ar, err)
	}
	clone := t.TempDir()
	g.run(clone, "clone", "-q", url, ".")
	if got := g.run(clone, "log", "-1", "--format=%an|%cn|%s"); got != "Bea|Forge Bot|shout two" || g.run(clone, "rev-parse", "HEAD") != ar.GetCommitId() {
		t.Fatalf("main after ApplyPatch: %s", got)
	}

	// The same change made differently on main: the series conflicts.
	writeFile(t, filepath.Join(clone, "a.txt"), "one\nTwo\nthree\n")
	g.run(clone, "-c", "core.hooksPath=/dev/null", "commit", "-q", "-am", "mixed-case two")
	tip := g.run(clone, "rev-parse", "HEAD")
	g.run(clone, "push", "-q", "origin", "main")
	_, err = apply(tip)
	code(t, err, codes.FailedPrecondition)
	var conflicts *gitv1.ListConflictsResponse
	for _, d := range status.Convert(err).Details() {
		if x, ok := d.(*gitv1.ListConflictsResponse); ok {
			conflicts = x
		}
	}
	if conflicts == nil || len(conflicts.GetConflicts()) != 1 || string(conflicts.GetConflicts()[0].GetPath()) != "a.txt" ||
		!strings.Contains(string(conflicts.GetConflicts()[0].GetMessage()), "shout two") {
		t.Fatalf("conflicts = %v (%v)", conflicts, err)
	}
	c.Check(t)
}
