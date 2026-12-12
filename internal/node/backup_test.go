package node

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hyperspike/gitdb/internal/gitexec"
	"github.com/hyperspike/gitdb/internal/keys"
	"github.com/hyperspike/gitdb/internal/objstore"
	"github.com/hyperspike/gitdb/internal/reflog"
	"github.com/hyperspike/gitdb/internal/transport"
)

// TestBackup: a full bundle and an incremental on top of it are real git bundles once
// decrypted (git clones the one and fetches the other), the manifest names no refs, and a
// replica not at the requested generation refuses.
func TestBackup(t *testing.T) {
	n, st, c := setup(t)
	ctx := context.Background()
	objs := objstore.NewMem()
	n.cfg.Objects = objs
	n.cfg.Log = slog.New(slog.DiscardHandler)
	kek := &keys.FileOrgKEKs{Dir: t.TempDir()}
	if _, err := n.CreateRepo(ctx, 7, "sha1", 0); err != nil {
		t.Fatal(err)
	}
	gen := transport.Generation(0)
	push := func(tip, base string, u ...reflog.Update) {
		t.Helper()
		gen++
		tx := transport.TxID{byte(gen)} // #nosec G115 -- small test generations
		cmds := make([]transport.Command, len(u))
		for i, x := range u {
			cmds[i] = transport.Command{Name: x.Name, New: raw(t, x.New)}
			if x.Old != "" {
				cmds[i].Old = raw(t, x.Old)
			}
		}
		if _, err := n.Prepare(ctx, transport.PrepareHeader{Repo: 7, Tx: tx, Commands: cmds}, bytes.NewReader(c.pack(tip, base))); err != nil {
			t.Fatal(err)
		}
		if _, err := n.Promote(ctx, 7, tx); err != nil {
			t.Fatal(err)
		}
		st.commit(gen, u...)
		if _, err := n.Apply(ctx, 7, gen); err != nil {
			t.Fatal(err)
		}
	}
	backup := func(kind string, base transport.Generation, exclude []string) transport.BackupResult {
		t.Helper()
		k, err := kek.For(ctx, 3, true)
		if err != nil {
			t.Fatal(err)
		}
		dek, header, _, err := keys.Seal(ctx, k, keys.BundleAAD(3, 7, int64(gen), kind))
		if err != nil {
			t.Fatal(err)
		}
		res, err := n.Backup(ctx, transport.BackupRequest{Repo: 7, Org: 3, ObjectFormat: "sha1", Generation: gen, Kind: kind,
			Base: base, Exclude: exclude, DEK: dek, Header: header})
		if err != nil {
			t.Fatalf("backup %s: %v", kind, err)
		}
		return res
	}
	// decrypt writes the plaintext bundle to a file.
	decrypt := func(res transport.BackupResult, g transport.Generation, kind string) string {
		t.Helper()
		k, _ := kek.For(ctx, 3, false)
		r, _ := objs.Get(ctx, res.Key)
		pt, _, err := keys.Decrypt(ctx, r, k, keys.BundleAAD(3, 7, int64(g), kind))
		if err != nil {
			t.Fatal(err)
		}
		b, err := io.ReadAll(pt)
		if err != nil {
			t.Fatal(err)
		}
		f := filepath.Join(t.TempDir(), kind+".bundle")
		if err := os.WriteFile(f, b, 0o600); err != nil {
			t.Fatal(err)
		}
		return f
	}

	c1 := c.commit("one\n", "")
	push(c1, "", reflog.Update{Name: "refs/heads/main", New: c1})
	full := backup("full", 0, nil)
	if full.Refs != 1 || len(full.Tips) != 1 || full.Tips[0] != c1 || full.Key != "repos/7/backups/1-full.bundle" {
		t.Fatalf("full: %+v", full)
	}

	c2 := c.commit("two\n", c1)
	push(c2, c1, reflog.Update{Name: "refs/heads/main", Old: c1, New: c2}, reflog.Update{Name: "refs/tags/v1", New: c1})
	if _, err := n.Backup(ctx, transport.BackupRequest{Repo: 7, Org: 3, Generation: 1, Kind: "full"}); !errors.Is(err, transport.ErrConflict) {
		t.Fatalf("backup of generation 1 on a replica at 2: %v", err)
	}
	incr := backup("incremental", 1, full.Tips)
	if incr.Key != "repos/7/backups/2-incr-1.bundle" || incr.Refs != 2 {
		t.Fatalf("incremental: %+v", incr)
	}

	// The manifest is there, written after the bundle, and names no refs.
	mr, err := objs.Get(ctx, ManifestKey(incr.Key))
	if err != nil {
		t.Fatal(err)
	}
	mb, _ := io.ReadAll(mr)
	var m BackupManifest
	if err := json.Unmarshal(mb, &m); err != nil || m.Generation != 2 || m.BaseGeneration != 1 || m.Bytes != incr.Bytes {
		t.Fatalf("manifest %s: %v", mb, err)
	}
	if strings.Contains(string(mb), "refs/") {
		t.Fatalf("manifest names refs: %s", mb)
	}
	// The ciphertext doesn't show the refs either.
	cr, _ := objs.Get(ctx, incr.Key)
	cb, _ := io.ReadAll(cr)
	if bytes.Contains(cb, []byte("refs/heads/main")) {
		t.Fatal("bundle stored in the clear")
	}

	g := func(dir string, args ...string) string {
		t.Helper()
		out, err := n.cfg.Git.Output(ctx, gitexec.Cmd{Dir: dir, Args: args})
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(string(out))
	}
	dst := t.TempDir()
	g(dst, "clone", "-q", "--bare", decrypt(full, 1, "full"), "r.git")
	repo := filepath.Join(dst, "r.git")
	if got := g(repo, "rev-parse", "refs/heads/main"); got != c1 {
		t.Fatalf("restored main %s, want %s", got, c1)
	}
	incrFile := decrypt(incr, 2, "incremental")
	g(repo, "bundle", "verify", "-q", incrFile)
	g(repo, "fetch", "-q", incrFile, "+refs/*:refs/*")
	if got := g(repo, "rev-parse", "refs/heads/main", "refs/tags/v1"); got != c2+"\n"+c1 {
		t.Fatalf("after the incremental: %s", got)
	}
	g(repo, "fsck", "--strict")
}
