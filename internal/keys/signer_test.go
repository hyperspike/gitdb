package keys

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// verifySSHSig checks an armored signature of msg with ssh-keygen -Y verify, as git does
// for gpg.format=ssh, against an allowed-signers file of keys.
func verifySSHSig(t *testing.T, msg, armored []byte, keys ...SigningKey) error {
	t.Helper()
	if _, err := exec.LookPath("ssh-keygen"); err != nil {
		t.Skip("no ssh-keygen")
	}
	dir := t.TempDir()
	var allowed bytes.Buffer
	for _, k := range keys {
		ak, err := SSHAuthorizedKey(k)
		if err != nil {
			t.Fatal(err)
		}
		allowed.WriteString("gitdb@example.com namespaces=\"git\" " + ak + "\n")
	}
	af, sf := filepath.Join(dir, "allowed"), filepath.Join(dir, "sig")
	if err := os.WriteFile(af, allowed.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(sf, armored, 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("ssh-keygen", "-Y", "verify", "-f", af, "-I", "gitdb@example.com", "-n", "git", "-s", sf) // #nosec G204 -- test
	cmd.Stdin = bytes.NewReader(msg)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Logf("ssh-keygen: %s", out)
	}
	return err
}

func TestFileSignerSSHSig(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	s, err := ParseSigner("file:"+dir, "")
	if err != nil {
		t.Fatal(err)
	}
	msg := []byte("tree 4b825dc642cb6eb9a060e54bf8d69288fbee4904\nauthor A <a@x> 1 +0000\ncommitter A <a@x> 1 +0000\n\nhello\n")
	// Org 7 has no key: the instance key, made on first use, signs.
	armored, key, err := SSHSign(ctx, s, 7, msg)
	if err != nil {
		t.Fatal(err)
	}
	if key.Name != "gitdb-signing" || key.Org != 0 || key.Version != 1 || !bytes.HasPrefix(armored, []byte("-----BEGIN SSH SIGNATURE-----\n")) {
		t.Fatalf("signed by %+v:\n%s", key, armored)
	}
	if err := verifySSHSig(t, msg, armored, key); err != nil {
		t.Fatalf("the instance key's signature doesn't verify: %v", err)
	}
	if err := verifySSHSig(t, append(msg, 'x'), armored, key); err == nil {
		t.Fatal("a changed message verifies")
	}

	// Org 7 gets a key: it signs from then on; rotating adds a version and keeps the old.
	if err := RotateFileSigningKey(dir, 7); err != nil {
		t.Fatal(err)
	}
	a1, k1, err := SSHSign(ctx, s, 7, msg)
	if err != nil || k1.Name != "gitdb-signing-org-7" || k1.Version != 1 {
		t.Fatalf("org key: %+v, %v", k1, err)
	}
	if err := verifySSHSig(t, msg, a1, key); err == nil {
		t.Fatal("the org's signature verifies with the instance key")
	}
	if err := RotateFileSigningKey(dir, 7); err != nil {
		t.Fatal(err)
	}
	a2, k2, err := SSHSign(ctx, s, 7, msg)
	if err != nil || k2.Version != 2 || bytes.Equal(k1.Public, k2.Public) {
		t.Fatalf("rotated: %+v, %v", k2, err)
	}
	ks, err := s.Keys(ctx, 7)
	if err != nil || len(ks) != 2 || ks[0].Version != 1 || ks[1].Version != 2 {
		t.Fatalf("Keys(7) = %+v, %v", ks, err)
	}
	for _, c := range []struct {
		sig []byte
		key SigningKey
	}{{a1, k1}, {a2, k2}} {
		if err := verifySSHSig(t, msg, c.sig, ks...); err != nil {
			t.Fatalf("v%d doesn't verify against the listed keys: %v", c.key.Version, err)
		}
	}
	if ks, err := s.Keys(ctx, 8); err != nil || len(ks) != 0 {
		t.Fatalf("Keys(8) = %+v, %v", ks, err)
	}
}

// gpgVerify imports pubs into a fresh keyring and runs gpg --verify on sig over msg; it
// returns gpg's status output.
func gpgVerify(t *testing.T, msg, sig []byte, pubs ...[]byte) (string, error) {
	t.Helper()
	gpg, err := exec.LookPath("gpg")
	if err != nil {
		t.Skip("no gpg")
	}
	home, err := os.MkdirTemp("", "gpg") // short: gpg's socket paths are short
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(home) })
	if err := os.Chmod(home, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, p := range pubs {
		cmd := exec.Command(gpg, "--homedir", home, "--batch", "--import") // #nosec G204 -- test
		cmd.Stdin = bytes.NewReader(p)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("gpg --import: %v\n%s", err, out)
		}
	}
	dir := t.TempDir()
	mf, sf := filepath.Join(dir, "msg"), filepath.Join(dir, "msg.asc")
	if err := os.WriteFile(mf, msg, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(sf, sig, 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(gpg, "--homedir", home, "--batch", "--status-fd", "1", "--verify", sf, mf) // #nosec G204 -- test
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func TestFileSignerOpenPGP(t *testing.T) {
	ctx := context.Background()
	f := &FileSigner{Dir: t.TempDir()}
	msg := []byte("tree 4b825dc642cb6eb9a060e54bf8d69288fbee4904\nauthor A <a@x> 1 +0000\ncommitter A <a@x> 1 +0000\n\nm\n")
	sig, k, err := PGPSign(ctx, f, 0, msg, time.Now())
	if err != nil || k.Org != 0 || !bytes.HasPrefix(sig, []byte("-----BEGIN PGP SIGNATURE-----\n")) {
		t.Fatalf("PGPSign = %s, %+v, %v", sig, k, err)
	}
	pub, err := PGPPublicKey(ctx, f, k, "gitdb")
	if err != nil {
		t.Fatal(err)
	}
	out, err := gpgVerify(t, msg, sig, pub)
	if err != nil || !strings.Contains(out, "[GNUPG:] GOODSIG") || !strings.Contains(out, PGPFingerprint(k)) {
		t.Fatalf("gpg --verify: %v\n%s", err, out)
	}
	if out, err := gpgVerify(t, append(msg, 'x'), sig, pub); err == nil || strings.Contains(out, "GOODSIG") {
		t.Fatalf("a changed message verifies:\n%s", out)
	}
	// An org key, rotated: the old version still certifies and verifies what it signed.
	if _, err := f.RotateKey(ctx, 5); err != nil {
		t.Fatal(err)
	}
	old, k1, err := PGPSign(ctx, f, 5, msg, time.Now())
	if err != nil || k1.Org != 5 || k1.Version != 1 {
		t.Fatalf("org PGPSign = %+v, %v", k1, err)
	}
	if _, err := f.RotateKey(ctx, 5); err != nil {
		t.Fatal(err)
	}
	ks, err := f.Keys(ctx, 5)
	if err != nil || len(ks) != 2 {
		t.Fatal(ks, err)
	}
	var pubs [][]byte
	for _, k := range ks {
		p, err := PGPPublicKey(ctx, f, k, "gitdb (acme)")
		if err != nil {
			t.Fatal(err)
		}
		pubs = append(pubs, p)
	}
	if out, err := gpgVerify(t, msg, old, pubs...); err != nil || !strings.Contains(out, PGPFingerprint(ks[0])) {
		t.Fatalf("the old version's signature: %v\n%s", err, out)
	}
	if PGPFingerprint(ks[0]) == PGPFingerprint(ks[1]) || PGPFingerprint(ks[0]) != PGPFingerprint(k1) {
		t.Fatal("fingerprints don't follow the versions")
	}
}

// A copy of the key dir, such as a Kubernetes Secret's volume, whose files are as
// new as the pod, keeps the key's OpenPGP fingerprint through its .created file.
func TestFileSignerCreatedFile(t *testing.T) {
	ctx := context.Background()
	src := &FileSigner{Dir: t.TempDir()}
	if _, _, err := src.Sign(ctx, 0, []byte("m")); err != nil { // makes the instance key
		t.Fatal(err)
	}
	ks, err := src.Keys(ctx, 0)
	if err != nil || len(ks) != 1 {
		t.Fatal(ks, err)
	}
	want := PGPFingerprint(ks[0])
	name := SigningKeyName(0) + ".1"
	copyDir := func(withCreated bool) *FileSigner {
		dst := &FileSigner{Dir: t.TempDir()}
		exts := []string{".key"}
		if withCreated {
			exts = append(exts, ".created")
		}
		for _, ext := range exts {
			b, err := os.ReadFile(filepath.Join(src.Dir, name+ext))
			if err != nil {
				t.Fatal(err)
			}
			p := filepath.Join(dst.Dir, name+ext)
			if err := os.WriteFile(p, b, 0o600); err != nil {
				t.Fatal(err)
			}
			later := time.Now().Add(time.Hour)
			if err := os.Chtimes(p, later, later); err != nil {
				t.Fatal(err)
			}
		}
		return dst
	}
	got, err := copyDir(true).Keys(ctx, 0)
	if err != nil || len(got) != 1 || PGPFingerprint(got[0]) != want || !got[0].Created.Equal(ks[0].Created.Truncate(time.Second)) {
		t.Errorf("with .created: %+v, %v; want fingerprint %s", got, err, want)
	}
	// Without it the modification time is taken, as before, and the fingerprint moves.
	got, err = copyDir(false).Keys(ctx, 0)
	if err != nil || len(got) != 1 || PGPFingerprint(got[0]) == want {
		t.Errorf("without .created: %+v, %v", got, err)
	}
	bad := copyDir(true)
	if err := os.WriteFile(filepath.Join(bad.Dir, name+".created"), []byte("yesterday\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := bad.Keys(ctx, 0); err == nil || !strings.Contains(err.Error(), "Unix time") {
		t.Errorf("a bad .created: %v", err)
	}
}
