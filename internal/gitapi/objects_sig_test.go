package gitapi

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha512"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/crypto/ssh"

	gitv1 "github.com/hyperspike/gitdb/api/gen/gitdb/git/v1"
)

// TestCommitSignature: what commitSignature cuts out is what git verifies:
// the payload is the object git cat-file shows less the gpgsig header.
func TestCommitSignature(t *testing.T) {
	obj := "tree 4b825dc642cb6eb9a060e54bf8d69288fbee4904\n" +
		"author A <a@x> 1700000000 +0000\n" +
		"committer A <a@x> 1700000000 +0000\n" +
		"gpgsig -----BEGIN SSH SIGNATURE-----\n" +
		" U1NIU0lH\n" +
		" -----END SSH SIGNATURE-----\n" +
		"mergetag object 1\n" +
		" type commit\n" +
		"\n" +
		"msg\n\nbody\n"
	sig, payload := commitSignature([]byte(obj), false)
	if string(sig) != "-----BEGIN SSH SIGNATURE-----\nU1NIU0lH\n-----END SSH SIGNATURE-----\n" {
		t.Fatalf("sig %q", sig)
	}
	want := "tree 4b825dc642cb6eb9a060e54bf8d69288fbee4904\nauthor A <a@x> 1700000000 +0000\n" +
		"committer A <a@x> 1700000000 +0000\nmergetag object 1\n type commit\n\nmsg\n\nbody\n"
	if string(payload) != want {
		t.Fatalf("payload %q", payload)
	}
	if s, p := commitSignature([]byte("tree x\n\nm\n"), false); s != nil || p != nil {
		t.Fatal("an unsigned commit")
	}
	// sha256 takes gpgsig-sha256 and leaves gpgsig in the payload.
	two := "tree x\ngpgsig A\ngpgsig-sha256 B\n\nm\n"
	if s, p := commitSignature([]byte(two), true); string(s) != "B\n" || string(p) != "tree x\ngpgsig A\n\nm\n" {
		t.Fatalf("sha256: %q %q", s, p)
	}
}

// TestGetCommitSignature: a commit git signs with an SSH key comes back, with
// include_signature, as a signature that verifies over its payload (as
// ssh-keygen -Y verify checks it: SSHSIG over the payload's SHA-512).
func TestGetCommitSignature(t *testing.T) {
	f := newFixture(t)
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	block, err := ssh.MarshalPrivateKey(priv, "ada")
	if err != nil {
		t.Fatal(err)
	}
	key := filepath.Join(t.TempDir(), "id")
	if err := os.WriteFile(key, pem.EncodeToMemory(block), 0o600); err != nil {
		t.Fatal(err)
	}
	git(t, f.work, "-c", "gpg.format=ssh", "-c", "user.signingkey="+key, "commit", "-q", "-S", "--allow-empty", "-m", "signed")
	id := git(t, f.work, "rev-parse", "HEAD")
	cl := gitv1.NewCommitServiceClient(f.conn)
	plain, err := cl.GetCommit(f.ctx, &gitv1.GetCommitRequest{Header: hdr(), Revision: id})
	if err != nil || !plain.GetCommit().GetSigned() || len(plain.GetCommit().GetSignature()) != 0 {
		t.Fatalf("without include_signature: %v %v", plain, err)
	}
	r, err := cl.GetCommit(f.ctx, &gitv1.GetCommitRequest{Header: hdr(), Revision: id, IncludeSignature: true})
	if err != nil {
		t.Fatal(err)
	}
	c := r.GetCommit()
	sp, err := ssh.NewPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	if err := verifySSHSIG(c.GetSignature(), c.GetSignedPayload(), sp); err != nil {
		t.Fatalf("verify: %v\npayload %q", err, c.GetSignedPayload())
	}
	if verifySSHSIG(c.GetSignature(), append(c.GetSignedPayload(), 'x'), sp) == nil {
		t.Fatal("a changed payload verifies")
	}
	gs, err := cl.GetCommits(f.ctx, &gitv1.GetCommitsRequest{Header: hdr(), Revisions: []string{id, f.ids["first"]}, IncludeSignature: true})
	if err != nil || len(gs.GetCommits()) != 2 || !bytes.Equal(gs.GetCommits()[0].GetSignature(), c.GetSignature()) ||
		gs.GetCommits()[1].GetSignature() != nil {
		t.Fatalf("GetCommits: %v %v", gs, err)
	}
}

// verifySSHSIG checks an armored SSHSIG signature (namespace git) of msg.
func verifySSHSIG(armored, msg []byte, want ssh.PublicKey) error {
	b64 := strings.Join(strings.Fields(strings.TrimSuffix(strings.TrimPrefix(strings.TrimSpace(string(armored)),
		"-----BEGIN SSH SIGNATURE-----"), "-----END SSH SIGNATURE-----")), "")
	blob, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		return err
	}
	if !bytes.HasPrefix(blob, []byte("SSHSIG")) {
		return errors.New("not SSHSIG")
	}
	var w struct {
		Version   uint32
		PublicKey []byte
		Namespace string
		Reserved  string
		Hash      string
		Signature []byte
	}
	if err := ssh.Unmarshal(blob[6:], &w); err != nil {
		return err
	}
	if !bytes.Equal(w.PublicKey, want.Marshal()) || w.Namespace != "git" || w.Hash != "sha512" {
		return errors.New("another key, namespace or hash")
	}
	var sig ssh.Signature
	if err := ssh.Unmarshal(w.Signature, &sig); err != nil {
		return err
	}
	h := sha512.Sum512(msg)
	signed := append([]byte("SSHSIG"), ssh.Marshal(struct {
		Namespace, Reserved, Hash string
		Digest                    []byte
	}{"git", "", "sha512", h[:]})...)
	return want.Verify(signed, &sig)
}
