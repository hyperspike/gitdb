package gitapi

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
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

// pgpVerifier returns git config that verifies OpenPGP signatures against pubs only: a gpg
// wrapper with a keyring of its own, which it fills before each verify.
func pgpVerifier(t *testing.T, pubs ...[]byte) []string {
	t.Helper()
	home, err := os.MkdirTemp("", "gpg") // short: gpg's socket paths are short
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(home) })
	if err := os.Chmod(home, 0o700); err != nil {
		t.Fatal(err)
	}
	asc := filepath.Join(home, "keys.asc")
	if err := os.WriteFile(asc, bytes.Join(pubs, nil), 0o600); err != nil {
		t.Fatal(err)
	}
	wrapper := filepath.Join(home, "gpg.sh")
	script := "#!/bin/sh\ngpg --homedir '" + home + "' --batch --quiet --import '" + asc + "' >/dev/null 2>&1\nexec gpg --homedir '" + home + "' \"$@\"\n"
	if err := os.WriteFile(wrapper, []byte(script), 0o700); err != nil { // #nosec G306 -- a test script git must run
		t.Fatal(err)
	}
	return []string{"-c", "gpg.program=" + wrapper, "-c", "gpg.format=openpgp"}
}

// M6.G1 OpenPGP: with signing_format openpgp, commits and tags verify with git and gpg
// against the published, certified keys, and not against another key.
func TestServerSigningOpenPGP(t *testing.T) {
	f := newFixture(t)
	signer := &keys.FileSigner{Dir: t.TempDir()}
	f.signer = signer
	f.config = func(c *Config) { c.SigningFormat = "openpgp" }
	f.serve()
	if _, err := signer.RotateKey(context.Background(), 4); err != nil {
		t.Fatal(err)
	}
	tip := git(t, f.work, "rev-parse", "main")
	res, pack, err := f.compute(&nodev1.ComputeHeader{OrgId: 4, Op: &nodev1.ComputeHeader_MergeBranch{MergeBranch: &gitv1.MergeBranchRequest{
		TargetBranch: "main", ExpectedTarget: tip, Source: "feature", Committer: bob}}})
	if err != nil {
		t.Fatal(err)
	}
	f.land(res, pack)
	tr, pack, err := f.compute(&nodev1.ComputeHeader{OrgId: 4, Op: &nodev1.ComputeHeader_CreateTag{CreateTag: &gitv1.CreateTagRequest{
		Name: "pgp", Target: "main", Tagger: bob, Message: []byte("an OpenPGP-signed tag")}}})
	if err != nil {
		t.Fatal(err)
	}
	f.land(tr, pack)
	if obj := git(t, f.work, "cat-file", "-p", res.GetCommitId()); !strings.Contains(obj, "\ngpgsig -----BEGIN PGP SIGNATURE-----\n ") {
		t.Fatalf("the merge isn't OpenPGP-signed:\n%s", obj)
	}
	pub := func(org int64) []byte {
		ks, err := signer.Keys(context.Background(), org)
		if err != nil || len(ks) == 0 {
			t.Fatal(ks, err)
		}
		p, err := keys.PGPPublicKey(context.Background(), signer, ks[len(ks)-1], "gitdb (org)")
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	verify := func(cfg []string, what, id string) (string, error) {
		var stdout, stderr bytes.Buffer
		err := clientGit.Run(context.Background(), gitexec.Cmd{Dir: f.work, Stdout: &stdout, Stderr: &stderr,
			Args: append(slices.Clone(cfg), "verify-"+what, "--raw", id)})
		return stdout.String() + stderr.String(), err
	}
	good := pgpVerifier(t, pub(4))
	for what, id := range map[string]string{"commit": res.GetCommitId(), "tag": "pgp"} {
		if out, err := verify(good, what, id); err != nil || !strings.Contains(out, "GOODSIG") {
			t.Fatalf("git verify-%s: %v\n%s", what, err, out)
		}
	}
	if _, _, err := signer.Sign(context.Background(), 0, []byte("make the instance key")); err != nil {
		t.Fatal(err)
	}
	if out, err := verify(pgpVerifier(t, pub(0)), "commit", res.GetCommitId()); err == nil {
		t.Fatalf("org 4's commit verifies with the instance key:\n%s", out)
	}
}
