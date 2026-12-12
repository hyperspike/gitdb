package node

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"time"

	"github.com/hyperspike/gitdb/internal/failpoint"
	"github.com/hyperspike/gitdb/internal/gitexec"
	"github.com/hyperspike/gitdb/internal/keys"
	"github.com/hyperspike/gitdb/internal/transport"
)

// BackupManifest is a bundle's manifest, uploaded after the bundle: the commit marker (design
// §9.1). It names no refs: those are in the encrypted bundle, so a destroyed org KEK leaves
// nothing readable behind but sizes and generations.
type BackupManifest struct {
	Repo           int64     `json:"repo_id"`
	Generation     int64     `json:"generation"`
	Kind           string    `json:"kind"`
	BaseGeneration int64     `json:"base_generation,omitempty"`
	ObjectFormat   string    `json:"object_format"`
	Bundle         string    `json:"bundle"`
	SHA256         string    `json:"sha256"` // of the ciphertext
	Bytes          int64     `json:"bytes"`
	KEKRef         string    `json:"kek_ref"`
	KEKVersion     int       `json:"kek_version"`
	Cipher         string    `json:"cipher"`
	Created        time.Time `json:"created"`
}

// BundleKey is the object key of a backup bundle (design §9.1). The suffix makes every key
// new: after a point-in-time recovery of PostgreSQL, generations are numbered again from the
// recovered one, and a backup must not overwrite the bundles of the history that was lost.
func BundleKey(repo transport.RepoID, gen transport.Generation, kind string, base transport.Generation, suffix string) string {
	if kind == "incremental" {
		return fmt.Sprintf("repos/%d/backups/%d-incr-%d-%s.bundle", repo, gen, base, suffix)
	}
	return fmt.Sprintf("repos/%d/backups/%d-full-%s.bundle", repo, gen, suffix)
}

// ManifestKey is the object key of a bundle's manifest.
func ManifestKey(bundle string) string { return bundle + ".manifest.json" }

// Backup implements transport.NodeServer (design §9.2): under the repo lock, check that this
// replica is at the requested generation and read its refs, which by I2 are PostgreSQL's
// refs at it; release the lock; then bundle exactly those tips (minus the previous backup's
// for an incremental), encrypt the bundle under the sealed DEK as it streams, upload it, and
// upload the manifest last. Applies that land meanwhile don't matter: objects are immutable,
// and nothing reachable is pruned (I5).
func (n *Node) Backup(ctx context.Context, req transport.BackupRequest) (transport.BackupResult, error) {
	if n.cfg.Objects == nil {
		return transport.BackupResult{}, fmt.Errorf("%w: no object store configured", transport.ErrUnavailable)
	}
	if req.Kind != "full" && req.Kind != "incremental" {
		return transport.BackupResult{}, fmt.Errorf("%w: backup kind %q", transport.ErrRejected, req.Kind)
	}
	if err := n.inject(ctx, false); err != nil {
		return transport.BackupResult{}, err
	}
	if err := n.recoverOnce(ctx, req.Repo); err != nil {
		return transport.BackupResult{}, err
	}
	dir, err := n.repoExists(req.Repo)
	if err != nil {
		return transport.BackupResult{}, err
	}
	unlock := n.locks.lock(req.Repo)
	applied, err := n.cfg.Store.Applied(ctx, req.Repo)
	var refs []gitexec.Ref
	if err == nil && applied == req.Generation {
		refs, err = n.cfg.Git.ForEachRef(ctx, dir)
	}
	unlock()
	if err != nil {
		return transport.BackupResult{}, err
	}
	if applied != req.Generation {
		return transport.BackupResult{}, fmt.Errorf("%w: repo %d is applied to generation %d, not %d", transport.ErrConflict, req.Repo, applied, req.Generation)
	}
	var tips []string
	for _, r := range refs {
		if !slices.Contains(tips, r.OID) {
			tips = append(tips, r.OID)
		}
	}
	var exclude, prereqs []string
	if req.Kind == "incremental" {
		exclude = req.Exclude
		if prereqs, err = n.cfg.Git.PeelCommits(ctx, dir, exclude); err != nil {
			return transport.BackupResult{}, err
		}
	}

	var suffix [4]byte
	if _, err := rand.Read(suffix[:]); err != nil {
		return transport.BackupResult{}, err
	}
	key := BundleKey(req.Repo, req.Generation, req.Kind, req.Base, hex.EncodeToString(suffix[:]))
	aad := keys.BundleAAD(req.Org, int64(req.Repo), int64(req.Generation), req.Kind)
	pr, pw := io.Pipe()
	go func() {
		enc, err := keys.EncryptWith(pw, req.DEK, req.Header, aad)
		if err == nil {
			_, err = enc.Write(gitexec.BundleHeader(prereqs, refs))
		}
		if err == nil && len(tips) > 0 {
			err = n.cfg.Git.PackObjects(ctx, dir, tips, exclude, enc)
		}
		if err == nil {
			err = enc.Close()
		}
		pw.CloseWithError(err)
	}()
	sum, size, err := n.cfg.Objects.Put(ctx, key, pr)
	_ = pr.CloseWithError(errors.New("backup: upload ended"))
	if err != nil {
		return transport.BackupResult{}, fmt.Errorf("backup %s: %w", key, err)
	}
	h, err := keys.ReadHeader(bytes.NewReader(req.Header))
	if err != nil {
		return transport.BackupResult{}, err
	}
	m := BackupManifest{Repo: int64(req.Repo), Generation: int64(req.Generation), Kind: req.Kind, ObjectFormat: req.ObjectFormat,
		Bundle: key, SHA256: hex.EncodeToString(sum[:]), Bytes: size, KEKRef: h.KEKRef, KEKVersion: h.KEKVersion,
		Cipher: "aes-256-gcm-stream-v1", Created: time.Now().UTC()}
	if req.Kind == "incremental" {
		m.BaseGeneration = int64(req.Base)
	}
	mb, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return transport.BackupResult{}, err
	}
	if err := failpoint.Inject(failpoint.WithScope(ctx, string(n.cfg.ID)), failpoint.NodeBackupBeforeManifest); err != nil {
		return transport.BackupResult{}, err
	}
	if _, _, err := n.cfg.Objects.Put(ctx, ManifestKey(key), bytes.NewReader(mb)); err != nil {
		return transport.BackupResult{}, fmt.Errorf("backup manifest %s: %w", key, err)
	}
	n.cfg.Log.InfoContext(ctx, "backup uploaded", "repo", int64(req.Repo), "generation", int64(req.Generation),
		"kind", req.Kind, "bytes", size, "refs", len(refs))
	return transport.BackupResult{Key: key, Tips: tips, Refs: len(refs), SHA256: sum[:], Bytes: size}, nil
}
