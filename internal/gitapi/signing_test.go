package gitapi

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"google.golang.org/grpc/codes"

	gitv1 "github.com/hyperspike/gitdb/api/gen/gitdb/git/v1"
	nodev1 "github.com/hyperspike/gitdb/internal/gen/gitdb/node/v1"
	"github.com/hyperspike/gitdb/internal/gitexec"
	"github.com/hyperspike/gitdb/internal/keys"
)

// failingSigner can't reach its keys.
type failingSigner struct{}

func (failingSigner) Sign(context.Context, int64, []byte) ([]byte, keys.SigningKey, error) {
	return nil, keys.SigningKey{}, errors.New("transit is down")
}

func (failingSigner) Keys(context.Context, int64) ([]keys.SigningKey, error) { return nil, nil }

func (failingSigner) Orgs(context.Context) ([]int64, error) { return nil, nil }

// allowedSigners writes an allowed-signers file of the signer's keys for org and the
// instance, for git's gpg.ssh.allowedSignersFile.
func allowedSigners(t *testing.T, s keys.Signer, orgs ...int64) string {
	t.Helper()
	var b strings.Builder
	for _, org := range orgs {
		ks, err := s.Keys(context.Background(), org)
		if err != nil {
			t.Fatal(err)
		}
		for _, k := range ks {
			ak, err := keys.SSHAuthorizedKey(k)
			if err != nil {
				t.Fatal(err)
			}
			b.WriteString(`gitdb namespaces="git" ` + ak + "\n")
		}
	}
	p := filepath.Join(t.TempDir(), "allowed_signers")
	if err := os.WriteFile(p, []byte(b.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// M6.G1: the commits and tags writes make carry the server's SSH signature, which git
// verifies against the published keys; the org's key signs once it has one.
func TestServerSigning(t *testing.T) {
	f := newFixture(t) // git verifies SSH signatures with ssh-keygen, which must be on PATH
	dir := t.TempDir()
	signer := &keys.FileSigner{Dir: dir}
	f.signer = signer
	f.serve()

	merge := func(org int64) *nodev1.ComputeResult {
		t.Helper()
		tip := git(t, f.work, "rev-parse", "main")
		res, pack, err := f.compute(&nodev1.ComputeHeader{OrgId: org, Op: &nodev1.ComputeHeader_MergeBranch{MergeBranch: &gitv1.MergeBranchRequest{
			TargetBranch: "main", ExpectedTarget: tip, Source: "feature", Committer: bob}}})
		if err != nil {
			t.Fatal(err)
		}
		f.land(res, pack)
		return res
	}
	verify := func(what, id string, orgs ...int64) error {
		t.Helper()
		allowed := allowedSigners(t, signer, orgs...)
		var stdout, stderr bytes.Buffer // never one buffer for both
		err := clientGit.Run(context.Background(), gitexec.Cmd{Dir: f.work, Stdout: &stdout, Stderr: &stderr,
			Args: []string{"-c", "gpg.ssh.allowedSignersFile=" + allowed, "verify-" + what, id}})
		if err != nil {
			t.Logf("git verify-%s: %s%s", what, stdout.String(), stderr.String())
		}
		return err
	}

	// Org 3 has no key of its own: the instance key signs.
	res := merge(3)
	if obj := git(t, f.work, "cat-file", "-p", res.GetCommitId()); !strings.Contains(obj, "\ngpgsig -----BEGIN SSH SIGNATURE-----\n ") {
		t.Fatalf("the merge isn't signed:\n%s", obj)
	}
	if err := verify("commit", res.GetCommitId(), 0); err != nil {
		t.Fatalf("the instance key's signature doesn't verify: %v", err)
	}
	// The commit's id is git's for its bytes: its parents and tree are as without signing.
	if got := git(t, f.work, "rev-parse", res.GetCommitId()+"^2"); got != f.ids["feature"] {
		t.Fatalf("the merge's second parent is %s", got)
	}

	// Org 3 gets a key: later writes verify with it, earlier ones still with the instance's.
	if err := keys.RotateFileSigningKey(dir, 3); err != nil {
		t.Fatal(err)
	}
	git(t, f.work, "update-ref", "refs/heads/feature", f.ids["second"]) // something to merge again
	tip := git(t, f.work, "rev-parse", "main")
	pick, pack, err := f.compute(&nodev1.ComputeHeader{OrgId: 3, Op: &nodev1.ComputeHeader_CommitFiles{CommitFiles: &gitv1.CommitFilesHeader{
		Branch: "main", ExpectedTarget: tip, Committer: bob, Message: []byte("edit"),
		Actions: []*gitv1.FileAction{{Kind: gitv1.FileAction_KIND_CREATE, Path: []byte("signed.txt")}}}}}, "hello\n")
	if err != nil {
		t.Fatal(err)
	}
	f.land(pick, pack)
	if err := verify("commit", pick.GetCommitId(), 3); err != nil {
		t.Fatalf("the org key's signature doesn't verify: %v", err)
	}
	if err := verify("commit", pick.GetCommitId(), 0); err == nil {
		t.Fatal("the org's commit verifies with the instance key")
	}
	if err := verify("commit", res.GetCommitId(), 0); err != nil {
		t.Fatalf("the earlier commit stopped verifying: %v", err)
	}

	// Tags are signed too.
	tr, pack, err := f.compute(&nodev1.ComputeHeader{OrgId: 3, Op: &nodev1.ComputeHeader_CreateTag{CreateTag: &gitv1.CreateTagRequest{
		Name: "signed", Target: "main", Tagger: bob, Message: []byte("a signed tag")}}})
	if err != nil {
		t.Fatal(err)
	}
	f.land(tr, pack)
	if err := verify("tag", "signed", 3); err != nil {
		t.Fatalf("the tag's signature doesn't verify: %v", err)
	}

	// The signer down: required fails retryably; best_effort writes unsigned and counts it.
	f.signer = failingSigner{}
	f.serve()
	tip = git(t, f.work, "rev-parse", "main")
	edit := func() (*nodev1.ComputeResult, []byte, error) {
		return f.compute(&nodev1.ComputeHeader{OrgId: 3, Op: &nodev1.ComputeHeader_CommitFiles{CommitFiles: &gitv1.CommitFilesHeader{
			Branch: "main", ExpectedTarget: tip, Committer: bob, Message: []byte("edit"),
			Actions: []*gitv1.FileAction{{Kind: gitv1.FileAction_KIND_CREATE, Path: []byte("unsigned.txt")}}}}}, "hi\n")
	}
	_, _, err = edit()
	wantCode(t, err, codes.Unavailable)
	unsigned := 0
	f.bestEffort, f.onUnsigned = true, func() { unsigned++ }
	f.serve()
	u, pack, err := edit()
	if err != nil || unsigned != 1 {
		t.Fatalf("best effort: %v, %d unsigned", err, unsigned)
	}
	f.land(u, pack)
	if obj := git(t, f.work, "cat-file", "-p", u.GetCommitId()); strings.Contains(obj, "gpgsig") {
		t.Fatalf("a best-effort commit carries a signature:\n%s", obj)
	}
}
