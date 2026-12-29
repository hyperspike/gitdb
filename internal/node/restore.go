package node

import (
	"bufio"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/hyperspike/gitdb/internal/gitexec"
	"github.com/hyperspike/gitdb/internal/keys"
	"github.com/hyperspike/gitdb/internal/transport"
)

// Restore implements transport.NodeServer (design §9.2). It downloads each bundle of the
// chain from its URL, decrypts it with the DEK the reconciler unwrapped, and indexes its pack.
//
// Without Verify the packs go into Tx's quarantine, exactly as a push's pack does in Prepare;
// once the chain's refs are connected the txn is prepared, and Promote, Commit and Apply follow
// as for any push, so a restore moves the generation forward (I4). With Verify the chain is
// unpacked into a scratch repo, given the last bundle's refs, checked with fsck and removed:
// the daily restore test.
//
// Either way it returns the last bundle's refs, which the reconciler compares with ref_log.
func (n *Node) Restore(ctx context.Context, req transport.RestoreRequest) (transport.RestoreResult, error) {
	if err := n.inject(ctx, true); err != nil {
		return transport.RestoreResult{}, err
	}
	if len(req.Bundles) == 0 {
		return transport.RestoreResult{}, fmt.Errorf("%w: restore of no bundles", transport.ErrRejected)
	}
	n.waiting.Add(1)
	err := n.prepare.Acquire(ctx, 1)
	n.waiting.Add(-1)
	if err != nil {
		return transport.RestoreResult{}, err
	}
	defer n.prepare.Release(1)
	if req.Verify {
		return n.verifyChain(ctx, req)
	}

	var repoDir string
	if req.Rebuild {
		// Not restart recovery: a lost replica has no objects for its refs to converge to.
		// rebuildTarget checks the incarnation, and Promote refuses a replica with refs.
		repoDir, err = n.rebuildTarget(ctx, req.Repo, req.ObjectFormat)
	} else {
		repoDir, err = n.checkedRepo(ctx, req.Repo)
	}
	if err != nil {
		return transport.RestoreResult{}, err
	}
	if prev, err := n.readTx(req.Tx); err != nil {
		return transport.RestoreResult{}, err
	} else if prev != nil {
		if prev.Repo != req.Repo || prev.Restore == nil {
			return transport.RestoreResult{}, fmt.Errorf("%w: txn %s is not this restore", transport.ErrConflict, req.Tx)
		}
		return transport.RestoreResult{Refs: prev.Restore}, nil // a repeat
	}
	dir := n.txDir(req.Tx)
	if err := os.MkdirAll(filepath.Join(dir, "pack"), 0o750); err != nil {
		return transport.RestoreResult{}, err
	}
	ok := false
	defer func() {
		if !ok {
			_ = os.RemoveAll(dir)
		}
	}()
	q := n.quarantine(repoDir, req.Tx)
	rec := &txRecord{Repo: req.Repo, State: transport.TxnPrepared, Rebuild: req.Rebuild}
	refs, err := n.eachBundle(ctx, req.Bundles, func(in io.Reader) error {
		hash, err := n.cfg.Git.IndexPack(ctx, repoDir, q, in, 0)
		if err != nil {
			return rejected(ctx, err)
		}
		if rec.Pack == "" {
			rec.Pack = "pack-" + hash
		} else {
			rec.Packs = append(rec.Packs, "pack-"+hash)
		}
		return nil
	})
	if err != nil {
		return transport.RestoreResult{}, err
	}
	if req.Rebuild {
		if _, _, err := n.rebuildUpdates(ctx, repoDir, refs); err != nil {
			return transport.RestoreResult{}, err
		}
	}
	tips := make([]string, 0, len(refs))
	for _, r := range refs {
		tips = append(tips, r.Target)
	}
	if err := n.cfg.Git.CheckConnectivity(ctx, repoDir, q, tips); err != nil {
		return transport.RestoreResult{}, rejected(ctx, fmt.Errorf("restore connectivity check: %w", err))
	}
	if err := syncTree(dir); err != nil {
		return transport.RestoreResult{}, err
	}
	rec.Restore = refs
	if err := n.writeTx(req.Tx, rec); err != nil {
		return transport.RestoreResult{}, err
	}
	if err := syncDir(n.incoming); err != nil {
		return transport.RestoreResult{}, err
	}
	ok = true
	return transport.RestoreResult{Refs: refs}, nil
}

// rebuildTarget returns the directory of a lost replica to rebuild into, creating an empty
// repo if it is missing. Promote then refuses unless the repo's refs are none or already the
// chain's (a repeat): a replica with other refs isn't lost, and healing is how it catches up.
func (n *Node) rebuildTarget(ctx context.Context, repo transport.RepoID, objectFormat string) (string, error) {
	snap, err := n.cfg.Store.Snapshot(ctx, repo)
	if err != nil {
		return "", err
	}
	unlock := n.locks.lock(repo)
	defer unlock()
	return n.ensureRepo(ctx, repo, objectFormat, snap.Incarnation)
}

// setRebuiltRefs makes a rebuilt replica's refs exactly want, at promote.
func (n *Node) setRebuiltRefs(ctx context.Context, repoDir string, want []transport.BundleRef) error {
	ups, zero, err := n.rebuildUpdates(ctx, repoDir, want)
	if err != nil || len(ups) == 0 {
		return err
	}
	return n.updateRefs(ctx, repoDir, ups, zero)
}

// rebuildUpdates returns the ref creations that make repoDir's refs exactly want. The replica
// must hold no refs, or (a repeat) only want's; anything else is refused, since a replica with
// other refs isn't lost and healing is how it catches up.
func (n *Node) rebuildUpdates(ctx context.Context, repoDir string, want []transport.BundleRef) ([]gitexec.RefUpdate, string, error) {
	local, err := n.cfg.Git.ForEachRef(ctx, repoDir)
	if err != nil {
		return nil, "", err
	}
	have := make(map[string]string, len(local))
	for _, r := range local {
		have[r.Name] = r.OID
	}
	ups := make([]gitexec.RefUpdate, 0, len(want))
	zero := ""
	for _, r := range want {
		zero = strings.Repeat("0", len(r.Target))
		switch cur, ok := have[r.Name]; {
		case ok && cur == r.Target:
			delete(have, r.Name)
		case ok:
			return nil, "", fmt.Errorf("%w: rebuild: %s is at %s here, not the backup's %s; heal this replica instead",
				transport.ErrConflict, r.Name, cur, r.Target)
		default:
			ups = append(ups, gitexec.RefUpdate{Name: r.Name, New: r.Target})
		}
	}
	if len(have) > 0 {
		return nil, "", fmt.Errorf("%w: rebuild: the replica has %d ref(s) the backup doesn't; heal it instead", transport.ErrConflict, len(have))
	}
	return ups, zero, nil
}

// verifyChain is the restore test: the chain into a scratch repo, the refs set, fsck.
func (n *Node) verifyChain(ctx context.Context, req transport.RestoreRequest) (transport.RestoreResult, error) {
	format := req.ObjectFormat
	if format == "" {
		format = "sha1"
	}
	scratch := filepath.Join(n.incoming, "verify-"+hex.EncodeToString(req.Tx[:]))
	_ = os.RemoveAll(scratch)
	defer func() { _ = os.RemoveAll(scratch) }()
	if err := n.cfg.Git.Init(ctx, scratch, format); err != nil {
		return transport.RestoreResult{}, err
	}
	refs, err := n.eachBundle(ctx, req.Bundles, func(in io.Reader) error {
		if _, err := n.cfg.Git.Unbundle(ctx, scratch, in); err != nil {
			return rejected(ctx, err)
		}
		return nil
	})
	if err != nil {
		return transport.RestoreResult{}, err
	}
	updates := make([]gitexec.RefUpdate, 0, len(refs))
	for _, r := range refs {
		updates = append(updates, gitexec.RefUpdate{Name: r.Name, New: r.Target})
	}
	if len(updates) > 0 {
		if err := n.cfg.Git.UpdateRefs(ctx, scratch, updates, strings.Repeat("0", len(refs[0].Target))); err != nil {
			return transport.RestoreResult{}, rejected(ctx, fmt.Errorf("restore test: set refs: %w", err))
		}
	}
	if err := n.cfg.Git.FsckConnectivity(ctx, scratch); err != nil {
		return transport.RestoreResult{}, rejected(ctx, fmt.Errorf("restore test: fsck: %w", err))
	}
	return transport.RestoreResult{Refs: refs}, nil
}

// eachBundle downloads and decrypts each bundle in order and hands index its pack (the stream
// after the bundle header). It returns the last bundle's refs.
func (n *Node) eachBundle(ctx context.Context, bundles []transport.RestoreBundle, index func(io.Reader) error) ([]transport.BundleRef, error) {
	var refs []gitexec.Ref
	for i, b := range bundles {
		err := func() error {
			body, err := download(ctx, b.URL)
			if err != nil {
				return err
			}
			defer func() { _ = body.Close() }()
			pt, _, err := keys.DecryptWithDEK(body, b.DEK, b.AAD)
			if err != nil {
				return fmt.Errorf("%w: bundle %d: %w", transport.ErrRejected, i, err)
			}
			br := bufio.NewReaderSize(pt, 64<<10)
			_, refs, err = gitexec.ReadBundleHeader(br)
			if err != nil {
				return fmt.Errorf("%w: bundle %d: %w", transport.ErrRejected, i, err)
			}
			if err := index(br); err != nil {
				return err
			}
			// The pack's trailer is authenticated with the rest: read to the end so a
			// truncated or tampered last chunk fails here.
			_, err = io.Copy(io.Discard, br)
			if err != nil {
				return fmt.Errorf("%w: bundle %d: %w", transport.ErrRejected, i, err)
			}
			return nil
		}()
		if err != nil {
			return nil, err
		}
	}
	out := make([]transport.BundleRef, len(refs))
	for i, r := range refs {
		out[i] = transport.BundleRef{Name: r.Name, Target: r.OID}
	}
	return out, nil
}

// download GETs a presigned bundle URL.
func download(ctx context.Context, raw string) (io.ReadCloser, error) {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") {
		return nil, fmt.Errorf("%w: bundle URL is not http(s)", transport.ErrRejected)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%w: download bundle: %w", transport.ErrUnavailable, err)
	}
	if resp.StatusCode != http.StatusOK {
		_ = resp.Body.Close()
		err := fmt.Errorf("download bundle: %s", resp.Status)
		if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusForbidden {
			return nil, errors.Join(transport.ErrRejected, err)
		}
		return nil, errors.Join(transport.ErrUnavailable, err)
	}
	return resp.Body, nil
}
