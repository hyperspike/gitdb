package gitapi

import (
	"bytes"
	"errors"
	"io"
	"os"
	"strings"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"

	gitv1 "github.com/hyperspike/gitdb/api/gen/gitdb/git/v1"
	nodev1 "github.com/hyperspike/gitdb/internal/gen/gitdb/node/v1"
	"github.com/hyperspike/gitdb/internal/gitexec"
)

var (
	ada = &gitv1.Signature{Name: []byte("Ada"), Email: []byte("ada@example.com"), When: timestamppb.New(timestamppb.Now().AsTime().Truncate(1e9)), Timezone: "+0100"}
	bob = &gitv1.Signature{Name: []byte("Bob"), Email: []byte("bob@example.com"), Timezone: "-0500"}
)

// compute runs one Compute call; each content goes as two chunks.
func (f *fixture) compute(h *nodev1.ComputeHeader, contents ...string) (*nodev1.ComputeResult, []byte, error) {
	f.t.Helper()
	h.RepoId, h.Head = 7, "refs/heads/main"
	st, err := nodev1.NewComputeServiceClient(f.conn).Compute(f.ctx)
	if err != nil {
		return nil, nil, err
	}
	// A server that refuses the call early ends the stream while contents are still going
	// out: Send then returns io.EOF, and the status it refused with comes from Recv.
	send := func() error {
		if err := st.Send(&nodev1.ComputeRequest{Msg: &nodev1.ComputeRequest_Header{Header: h}}); err != nil {
			return err
		}
		for _, c := range contents {
			half := len(c) / 2
			for i, part := range []string{c[:half], c[half:]} {
				if err := st.Send(&nodev1.ComputeRequest{Msg: &nodev1.ComputeRequest_Content{Content: &gitv1.FileContent{Data: []byte(part), Last: i == 1}}}); err != nil {
					return err
				}
			}
		}
		return st.CloseSend()
	}
	if err := send(); err != nil && !errors.Is(err, io.EOF) {
		return nil, nil, err
	}
	m, err := st.Recv()
	if err != nil {
		return nil, nil, err
	}
	var pack []byte
	for {
		p, err := st.Recv()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, nil, err
		}
		pack = append(pack, p.GetPack()...)
	}
	if m.GetResult().GetHasPack() != (len(pack) > 0) {
		f.t.Fatalf("has_pack %v with %d pack bytes", m.GetResult().GetHasPack(), len(pack))
	}
	return m.GetResult(), pack, nil
}

// land indexes the pack into the repo and applies the changes, as the push path would.
func (f *fixture) land(res *nodev1.ComputeResult, pack []byte) {
	f.t.Helper()
	if len(pack) > 0 {
		var stderr bytes.Buffer
		if err := clientGit.Run(f.ctx, gitexec.Cmd{Dir: f.work, Args: []string{"index-pack", "--strict", "--stdin", "--fix-thin"},
			Stdin: bytes.NewReader(pack), Stdout: io.Discard, Stderr: &stderr}); err != nil {
			f.t.Fatalf("index-pack: %v\n%s", err, stderr.String())
		}
	}
	for _, c := range res.GetChanges() {
		if c.GetNewTarget() == "" {
			git(f.t, f.work, "update-ref", "-d", c.GetName(), c.GetOldTarget())
		} else {
			git(f.t, f.work, "update-ref", c.GetName(), c.GetNewTarget(), c.GetOldTarget())
		}
	}
	// Every object the new tips reach is now in the repo.
	for _, c := range res.GetChanges() {
		if c.GetNewTarget() != "" {
			git(f.t, f.work, "rev-list", "--objects", "--quiet", c.GetNewTarget())
		}
	}
}

func TestUpdateRefsCompute(t *testing.T) {
	f := newFixture(t)
	up := func(cs ...*gitv1.RefChange) (*nodev1.ComputeResult, []byte, error) {
		return f.compute(&nodev1.ComputeHeader{Op: &nodev1.ComputeHeader_UpdateRefs{UpdateRefs: &gitv1.UpdateRefsRequest{Changes: cs}}})
	}
	tag := git(t, f.work, "rev-parse", "refs/tags/v1")
	res, pack, err := up(&gitv1.RefChange{Name: "refs/heads/x", NewTarget: f.ids["second"]},
		&gitv1.RefChange{Name: "refs/tags/v1-copy", NewTarget: tag},
		&gitv1.RefChange{Name: "refs/heads/feature", OldTarget: f.ids["feature"]})
	if err != nil {
		t.Fatal(err)
	}
	if len(pack) != 0 || len(res.GetChanges()) != 3 || res.GetGeneration() != 5 {
		t.Fatalf("result %v, %d pack bytes", res, len(pack))
	}
	_, _, err = up(&gitv1.RefChange{Name: "refs/heads/main", OldTarget: f.ids["second"], NewTarget: f.ids["first"]})
	wantCode(t, err, codes.Aborted)
	_, _, err = up(&gitv1.RefChange{Name: "refs/heads/main", NewTarget: f.ids["first"]})
	wantCode(t, err, codes.Aborted) // exists
	_, _, err = up(&gitv1.RefChange{Name: "refs/heads/y", NewTarget: f.ids["orphan"]})
	wantCode(t, err, codes.NotFound) // F5
	_, _, err = up(&gitv1.RefChange{Name: "refs/heads/y", NewTarget: git(t, f.work, "rev-parse", "HEAD^{tree}")})
	wantCode(t, err, codes.NotFound)
	_, _, err = up(&gitv1.RefChange{Name: "heads/y", NewTarget: f.ids["first"]})
	wantCode(t, err, codes.InvalidArgument)
	_, _, err = up(&gitv1.RefChange{Name: "refs/heads/y", NewTarget: f.ids["first"]}, &gitv1.RefChange{Name: "refs/heads/y", NewTarget: f.ids["first"]})
	wantCode(t, err, codes.InvalidArgument)
}

func TestCommitFiles(t *testing.T) {
	f := newFixture(t)
	acts := []*gitv1.FileAction{
		{Kind: gitv1.FileAction_KIND_CREATE, Path: []byte("docs/new\xff.txt")},
		{Kind: gitv1.FileAction_KIND_UPDATE, Path: []byte("DOCS.md"), Executable: true},
		{Kind: gitv1.FileAction_KIND_DELETE, Path: []byte("bin.dat")},
		{Kind: gitv1.FileAction_KIND_MOVE, Path: []byte("cmd/main.go"), PreviousPath: []byte("src/main.go")},
	}
	h := &gitv1.CommitFilesHeader{Branch: "main", ExpectedTarget: f.ids["rename"], Author: ada, Committer: bob, Message: []byte("web edit")}
	h.Actions = acts
	res, pack, err := f.compute(&nodev1.ComputeHeader{Op: &nodev1.ComputeHeader_CommitFiles{CommitFiles: h}}, "new file\n", "docs v2\n")
	if err != nil {
		t.Fatal(err)
	}
	if len(pack) == 0 || len(res.GetChanges()) != 1 || res.GetChanges()[0].GetOldTarget() != f.ids["rename"] {
		t.Fatalf("result %v", res)
	}
	f.land(res, pack)
	id := res.GetCommitId()
	if got := git(t, f.work, "log", "-1", "--format=%an <%ae> %cn %P %s", id); got != "Ada <ada@example.com> Bob "+f.ids["rename"]+" web edit" {
		t.Errorf("commit: %s", got)
	}
	if got := git(t, f.work, "-c", "core.quotePath=false", "ls-tree", "-r", "--format=%(objectmode) %(path)", id); got != "100755 DOCS.md\n100644 cmd/main.go\n100644 docs/new\xff.txt" {
		t.Errorf("tree:\n%s", got)
	}
	if got := git(t, f.work, "show", id+":DOCS.md"); got != "docs v2" {
		t.Errorf("DOCS.md: %q", got)
	}
	// The scratch quarantine is gone; the replica gained nothing until the pack landed.
	if ents, _ := os.ReadDir(f.scratch()); len(ents) != 0 {
		t.Errorf("scratch left behind: %v", ents)
	}

	for _, tc := range []struct {
		name string
		h    *gitv1.CommitFilesHeader
		want codes.Code
	}{
		{"stale", &gitv1.CommitFilesHeader{Branch: "main", ExpectedTarget: f.ids["rename"], Committer: bob,
			Actions: []*gitv1.FileAction{{Kind: gitv1.FileAction_KIND_DELETE, Path: []byte("cmd/main.go")}}}, codes.Aborted},
		{"exists", &gitv1.CommitFilesHeader{Branch: "main", ExpectedTarget: id, Committer: bob,
			Actions: []*gitv1.FileAction{{Kind: gitv1.FileAction_KIND_CREATE, Path: []byte("DOCS.md")}}}, codes.FailedPrecondition},
		{"under a file", &gitv1.CommitFilesHeader{Branch: "main", ExpectedTarget: id, Committer: bob,
			Actions: []*gitv1.FileAction{{Kind: gitv1.FileAction_KIND_CREATE, Path: []byte("DOCS.md/x")}}}, codes.FailedPrecondition},
		{"dotgit", &gitv1.CommitFilesHeader{Branch: "main", ExpectedTarget: id, Committer: bob,
			Actions: []*gitv1.FileAction{{Kind: gitv1.FileAction_KIND_CREATE, Path: []byte("a/.git/config")}}}, codes.InvalidArgument},
		{"no committer", &gitv1.CommitFilesHeader{Branch: "main", ExpectedTarget: id,
			Actions: []*gitv1.FileAction{{Kind: gitv1.FileAction_KIND_DELETE, Path: []byte("DOCS.md")}}}, codes.InvalidArgument},
	} {
		_, _, err := f.compute(&nodev1.ComputeHeader{Op: &nodev1.ComputeHeader_CommitFiles{CommitFiles: tc.h}}, "x")
		if status.Code(err) != tc.want {
			t.Errorf("%s: %v, want %v", tc.name, err, tc.want)
		}
	}

	// A new orphan branch: a root commit.
	res, pack, err = f.compute(&nodev1.ComputeHeader{Op: &nodev1.ComputeHeader_CommitFiles{CommitFiles: &gitv1.CommitFilesHeader{
		Branch: "wiki", Committer: bob, Message: []byte("wiki"),
		Actions: []*gitv1.FileAction{{Kind: gitv1.FileAction_KIND_CREATE, Path: []byte("Home.md")}}}}}, "# Home\n")
	if err != nil {
		t.Fatal(err)
	}
	f.land(res, pack)
	if got := git(t, f.work, "log", "--format=%P|%s", "refs/heads/wiki"); got != "|wiki" {
		t.Errorf("wiki: %q", got)
	}
}

func (f *fixture) scratch() string {
	f.t.Helper()
	// The fixture's server is the only one; its scratch dir is the one New emptied.
	return f.scratchDir
}

func TestMergeOperations(t *testing.T) {
	f := newFixture(t)
	merge := func(method gitv1.MergeMethod, target, expected, source string) (*nodev1.ComputeResult, []byte, error) {
		return f.compute(&nodev1.ComputeHeader{Op: &nodev1.ComputeHeader_MergeBranch{MergeBranch: &gitv1.MergeBranchRequest{
			TargetBranch: target, ExpectedTarget: expected, Source: source, Method: method, Committer: bob}}})
	}
	_, _, err := merge(gitv1.MergeMethod_MERGE_METHOD_FAST_FORWARD, "main", f.ids["rename"], "feature")
	wantCode(t, err, codes.FailedPrecondition)
	res, _, err := merge(gitv1.MergeMethod_MERGE_METHOD_MERGE, "main", f.ids["rename"], f.ids["first"])
	if err != nil || len(res.GetChanges()) != 0 || res.GetCommitId() != f.ids["rename"] {
		t.Fatalf("already merged: %v %v", res, err)
	}
	_, _, err = merge(gitv1.MergeMethod_MERGE_METHOD_MERGE, "main", f.ids["first"], "feature")
	wantCode(t, err, codes.Aborted)

	res, pack, err := merge(gitv1.MergeMethod_MERGE_METHOD_SQUASH, "main", f.ids["rename"], "feature")
	if err != nil {
		t.Fatal(err)
	}
	// Not in the repo until the pack lands: the compute wrote only to its scratch.
	if err := clientGit.Run(f.ctx, gitexec.Cmd{Dir: f.work, Args: []string{"cat-file", "-e", res.GetCommitId()}}); err == nil {
		t.Fatal("the squash commit is in the repo before its pack landed")
	}
	f.land(res, pack)
	if got := git(t, f.work, "log", "-1", "--format=%P", res.GetCommitId()); got != f.ids["rename"] {
		t.Errorf("squash parents %q", got)
	}
	squash := res.GetCommitId()

	// Rebase feature onto the squash: one commit, its author kept.
	git(t, f.work, "branch", "topic", f.ids["feature"])
	write(t, f.work, "t.txt", "topic\n")
	git(t, f.work, "checkout", "-q", "topic")
	git(t, f.work, "add", "t.txt")
	git(t, f.work, "commit", "-q", "-m", "topic commit")
	topic := git(t, f.work, "rev-parse", "HEAD")
	git(t, f.work, "checkout", "-q", "main")
	res, pack, err = merge(gitv1.MergeMethod_MERGE_METHOD_REBASE, "main", squash, "topic")
	if err != nil {
		t.Fatal(err)
	}
	f.land(res, pack)
	if got := git(t, f.work, "log", "--format=%an %cn %s", squash+".."+res.GetCommitId()); got != "Bob Bob topic commit\nAda Bob feature" &&
		got != "Ada Bob topic commit\nAda Bob feature" {
		t.Errorf("rebased:\n%s", got)
	}
	_ = topic

	// Merge commit.
	res, pack, err = merge(gitv1.MergeMethod_MERGE_METHOD_UNSPECIFIED, "feature", f.ids["feature"], "main")
	if err != nil {
		t.Fatal(err)
	}
	f.land(res, pack)
	if got := git(t, f.work, "log", "-1", "--format=%P|%s", res.GetCommitId()); !strings.HasPrefix(got, f.ids["feature"]+" ") || !strings.HasSuffix(got, "|Merge main into feature") {
		t.Errorf("merge: %q", got)
	}

	// Cherry-pick and revert.
	main := git(t, f.work, "rev-parse", "refs/heads/main")
	_, _, err = f.compute(&nodev1.ComputeHeader{Op: &nodev1.ComputeHeader_Revert{Revert: &gitv1.RevertRequest{
		Branch: "main", ExpectedTarget: main, Commit: res.GetCommitId() + "^", Committer: bob}}})
	wantCode(t, err, codes.InvalidArgument) // revisions are refs or ids, never expressions
	res, pack, err = f.compute(&nodev1.ComputeHeader{Op: &nodev1.ComputeHeader_Revert{Revert: &gitv1.RevertRequest{
		Branch: "reverted", StartPoint: "main", Commit: topic, Committer: bob}}})
	if err != nil {
		t.Fatal(err)
	}
	f.land(res, pack)
	if got := git(t, f.work, "log", "-1", "--format=%s", "refs/heads/reverted"); got != `Revert "topic commit"` {
		t.Errorf("revert: %q", got)
	}
	if _, err := os.Stat(f.work + "/.git"); err != nil {
		t.Fatal(err)
	}
	_, _, err = f.compute(&nodev1.ComputeHeader{Op: &nodev1.ComputeHeader_CherryPick{CherryPick: &gitv1.CherryPickRequest{
		Branch: "main", ExpectedTarget: main, Commit: topic, Committer: bob}}})
	wantCode(t, err, codes.FailedPrecondition) // already on main
}

func TestConflicts(t *testing.T) {
	f := newFixture(t)
	for _, side := range []string{"left", "right"} {
		git(t, f.work, "checkout", "-q", "-b", side, f.ids["rename"])
		write(t, f.work, "DOCS.md", "hello\n"+side+"\n")
		git(t, f.work, "add", "-A")
		git(t, f.work, "commit", "-q", "-m", side)
	}
	git(t, f.work, "checkout", "-q", "main")
	left := git(t, f.work, "rev-parse", "refs/heads/left")
	cc := gitv1.NewConflictServiceClient(f.conn)
	m, err := cc.CheckMergeable(f.ctx, &gitv1.CheckMergeableRequest{Header: hdr(), Target: "left", Source: "right"})
	if err != nil || m.GetMergeable() || m.GetConflictedPaths() != 1 {
		t.Fatalf("CheckMergeable: %v %v", m, err)
	}
	m, err = cc.CheckMergeable(f.ctx, &gitv1.CheckMergeableRequest{Header: hdr(), Target: "main", Source: "feature"})
	if err != nil || !m.GetMergeable() || m.GetTreeId() == "" {
		t.Fatalf("CheckMergeable: %v %v", m, err)
	}
	lc, err := cc.ListConflicts(f.ctx, &gitv1.ListConflictsRequest{Header: hdr(), Target: "left", Source: "right"})
	if err != nil {
		t.Fatal(err)
	}
	if lc.GetMergeBase() != f.ids["rename"] || len(lc.GetConflicts()) != 1 {
		t.Fatalf("ListConflicts: %v", lc)
	}
	if c := lc.GetConflicts()[0]; len(c.GetMerged()) != 0 {
		t.Fatal("merged without include_merged")
	}
	lm, err := cc.ListConflicts(f.ctx, &gitv1.ListConflictsRequest{Header: hdr(), Target: "left", Source: "right", IncludeMerged: true})
	if err != nil || len(lm.GetConflicts()) != 1 {
		t.Fatalf("ListConflicts include_merged: %v %v", lm, err)
	}
	if got := string(lm.GetConflicts()[0].GetMerged()); !strings.HasPrefix(got, "hello\n<<<<<<< ") ||
		!strings.Contains(got, "\nleft\n=======\nright\n>>>>>>> ") {
		t.Fatalf("merged %q", got)
	}
	c := lc.GetConflicts()[0]
	if string(c.GetPath()) != "DOCS.md" || c.GetType() != gitv1.Conflict_TYPE_CONTENT || c.GetBase().GetId() == "" ||
		len(c.GetHunks()) != 1 || c.GetHunks()[0].GetStartLine() != 2 ||
		string(bytes.Join(c.GetHunks()[0].GetOurs(), nil)) != "left" || string(bytes.Join(c.GetHunks()[0].GetTheirs(), nil)) != "right" {
		t.Fatalf("conflict: %v", c)
	}

	// The merge reports the conflicts; ResolveConflicts writes it.
	res, _, err := f.compute(&nodev1.ComputeHeader{Op: &nodev1.ComputeHeader_MergeBranch{MergeBranch: &gitv1.MergeBranchRequest{
		TargetBranch: "left", ExpectedTarget: left, Source: "right", Committer: bob}}})
	if err != nil || len(res.GetConflicts()) != 1 || len(res.GetChanges()) != 0 {
		t.Fatalf("conflicted merge: %v %v", res, err)
	}
	rh := &gitv1.ResolveConflictsHeader{TargetBranch: "left", ExpectedTarget: left, Source: "right", Committer: bob,
		Resolutions: []*gitv1.Resolution{{Path: []byte("DOCS.md")}}}
	res, pack, err := f.compute(&nodev1.ComputeHeader{Op: &nodev1.ComputeHeader_ResolveConflicts{ResolveConflicts: rh}}, "hello\nboth\n")
	if err != nil {
		t.Fatal(err)
	}
	f.land(res, pack)
	if got := git(t, f.work, "show", "refs/heads/left:DOCS.md"); got != "hello\nboth" {
		t.Errorf("resolved: %q", got)
	}
	if got := git(t, f.work, "log", "-1", "--format=%P", "refs/heads/left"); got != left+" "+git(t, f.work, "rev-parse", "refs/heads/right") {
		t.Errorf("parents %q", got)
	}
	rh.ExpectedTarget = res.GetCommitId()
	_, _, err = f.compute(&nodev1.ComputeHeader{Op: &nodev1.ComputeHeader_ResolveConflicts{ResolveConflicts: rh}}, "x")
	wantCode(t, err, codes.FailedPrecondition) // merged now: nothing conflicts
}

func TestParseMergeTreeHunks(t *testing.T) {
	data := []byte("a\n<<<<<<< ours\nx\ny\n=======\nz\n>>>>>>> theirs\nb\n<<<<<<< o\n||||||| base\nq\n=======\n>>>>>>> t\n")
	hs := hunks(data)
	if len(hs) != 2 || hs[0].GetStartLine() != 2 || len(hs[0].GetOurs()) != 2 || len(hs[0].GetTheirs()) != 1 ||
		hs[1].GetStartLine() != 5 || len(hs[1].GetOurs()) != 0 || len(hs[1].GetTheirs()) != 0 {
		t.Fatalf("hunks: %v", hs)
	}
}
