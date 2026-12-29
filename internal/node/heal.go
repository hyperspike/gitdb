package node

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/hyperspike/gitdb/internal/gitexec"
	"github.com/hyperspike/gitdb/internal/pktline"
	"github.com/hyperspike/gitdb/internal/transport"
)

// healAttempts bounds Heal's re-read-and-retry when its CAS loses (design §7 step 5).
const healAttempts = 3

// Heal implements transport.NodeServer (design §7). Under the repo lock it brings the local
// repo to exactly PostgreSQL's refs at the newest generation G' ≥ target and moves
// applied_generation to G':
//
//  1. read PostgreSQL's refs and generation in one statement (step 3);
//  2. fetch any objects they name that are missing here from sibling, over InternalFetch
//     (step 2; the order is swapped so the fetch asks for exactly what PG names);
//  3. check connectivity, then create, update and delete local refs to match, in one
//     update-ref transaction (step 4);
//  4. CAS applied_generation g → G' (step 5), re-reading and retrying if it loses.
//
// A repo that isn't on disk yet is created first, so Heal also seeds new replicas (M2.C3). A
// replica that is current but whose refs are wrong is repaired too, without moving its
// generation.
func (n *Node) Heal(ctx context.Context, repo transport.RepoID, target transport.Generation, sibling transport.NodeID) (transport.Generation, error) {
	if err := n.inject(ctx, false); err != nil {
		return 0, err
	}
	// A heal can be the first use of a repo after a restart: clear what a crash left first.
	if err := n.recoverOnce(ctx, repo); err != nil {
		return 0, err
	}
	unlock := n.locks.lock(repo)
	defer unlock()
	applied, err := n.cfg.Store.Applied(ctx, repo)
	if err != nil {
		return 0, err
	}
	for range healAttempts {
		snap, err := n.cfg.Store.Snapshot(ctx, repo)
		if err != nil {
			return applied, err
		}
		if snap.Generation < target {
			return applied, fmt.Errorf("%w: PostgreSQL has repo %d at generation %d, below the heal target %d",
				transport.ErrConflict, repo, snap.Generation, target)
		}
		repoDir, created, err := n.ensureRepoCreated(ctx, repo, snap.ObjectFormat, snap.Incarnation)
		if err != nil {
			return applied, err
		}
		// A fork borrows from its pool when the pool is here, so only what the pool lacks
		// is fetched; without it the sibling serves everything through its own alternates.
		_, err = n.linkPool(repoDir, snap.PoolID)
		if err == nil {
			err = n.converge(ctx, repo, repoDir, snap, sibling)
		}
		if err != nil {
			if created && applied > 0 {
				// A replica that was lost stays missing rather than empty, so the replica
				// check keeps reporting it (GitDBRepoReplicasLost; found in the M4.G1 rerun,
				// where a heal with no sibling to fetch from hid every lost replica).
				_ = os.RemoveAll(repoDir)
			}
			return applied, err
		}
		n.recovered.Store(repo, struct{}{}) // the refs are exactly PG's: nothing left to recover
		if snap.Generation <= applied {
			return applied, nil // refs repaired; the generation was already there
		}
		ok, err := n.cfg.Store.CASApplied(ctx, repo, applied, snap.Generation)
		if err != nil {
			return applied, err
		}
		if ok {
			n.cfg.Log.InfoContext(ctx, "healed", "repo", int64(repo), "from", int64(applied), "to", int64(snap.Generation), "sibling", string(sibling))
			return snap.Generation, nil
		}
		if applied, err = n.cfg.Store.Applied(ctx, repo); err != nil {
			return 0, err
		}
		if applied >= snap.Generation {
			return applied, nil
		}
	}
	return applied, fmt.Errorf("%w: repo %d: applied_generation kept moving while healing", transport.ErrConflict, repo)
}

// ensureRepo returns the repo's directory, creating an empty repo there if it is missing.
// The caller holds the repo lock.
func (n *Node) ensureRepo(ctx context.Context, repo transport.RepoID, objectFormat, incarnation string) (string, error) {
	dir, _, err := n.ensureRepoCreated(ctx, repo, objectFormat, incarnation)
	return dir, err
}

// ensureRepoCreated is ensureRepo, also saying whether it created the repo. A directory there
// stamped for another incarnation is quarantined and replaced. An unstamped one is left to its
// caller: Heal has run restart recovery, which adopts or quarantines it, and a rebuild's Promote
// refuses a replica with refs.
func (n *Node) ensureRepoCreated(ctx context.Context, repo transport.RepoID, objectFormat, incarnation string) (string, bool, error) {
	dir, err := n.repoExists(repo)
	if err == nil {
		stamp, serr := readIncarnation(dir)
		if serr != nil {
			return "", false, serr
		}
		if stamp != "" && stamp != incarnation {
			if err := n.quarantineRepo(ctx, repo, dir, "stamped with incarnation "+stamp+", PostgreSQL has "+incarnation); err != nil {
				return "", false, err
			}
			err = fmt.Errorf("%w: %d", transport.ErrRepoNotFound, repo)
		}
	}
	if errors.Is(err, transport.ErrRepoNotFound) {
		if err := n.createLocked(ctx, repo, objectFormat, incarnation); err != nil {
			return "", false, err
		}
		return n.RepoDir(repo), true, nil
	}
	return dir, false, err
}

// converge makes repoDir's refs exactly snap.Refs, fetching missing objects from sibling.
func (n *Node) converge(ctx context.Context, repo transport.RepoID, repoDir string, snap Snapshot, sibling transport.NodeID) error {
	if err := n.convergeHead(ctx, repoDir, snap.Head); err != nil {
		return err
	}
	local, err := n.cfg.Git.ForEachRef(ctx, repoDir)
	if err != nil {
		return err
	}
	have := make(map[string]string, len(local))
	for _, r := range local {
		have[r.Name] = r.OID
	}
	if maps.Equal(have, snap.Refs) {
		return nil
	}
	tips := slices.Compact(slices.Sorted(maps.Values(snap.Refs)))
	missing, err := n.cfg.Git.Missing(ctx, repoDir, nil, tips)
	if err != nil {
		return err
	}
	if len(missing) > 0 {
		if sibling == "" || n.cfg.Peers == nil {
			return fmt.Errorf("%w: repo %d needs objects and has no sibling to fetch them from", transport.ErrUnavailable, repo)
		}
		// Refs often share a tip: each have goes once, since stock upload-pack ACKs a repeat
		// of the first common one again.
		haves := slices.Compact(slices.Sorted(maps.Values(have)))
		if err := n.fetch(ctx, repo, repoDir, sibling, missing, haves); err != nil {
			return err
		}
		if still, err := n.cfg.Git.Missing(ctx, repoDir, nil, missing); err != nil {
			return err
		} else if len(still) > 0 {
			return fmt.Errorf("%w: sibling %s didn't send %d tips of repo %d", transport.ErrConflict, sibling, len(still), repo)
		}
	}
	// The objects named are here; their closure must be too before any ref points at them.
	if err := n.cfg.Git.CheckConnectivity(ctx, repoDir, nil, tips); err != nil {
		return fmt.Errorf("%w: repo %d is missing objects under PostgreSQL's refs: %v", transport.ErrConflict, repo, err)
	}
	zero := strings.Repeat("0", 40)
	if snap.ObjectFormat == "sha256" {
		zero = strings.Repeat("0", 64)
	}
	var ups []gitexec.RefUpdate
	for _, name := range slices.Sorted(maps.Keys(have)) {
		if _, keep := snap.Refs[name]; !keep {
			ups = append(ups, gitexec.RefUpdate{Name: name, Old: have[name]})
		}
	}
	for _, name := range slices.Sorted(maps.Keys(snap.Refs)) {
		if have[name] != snap.Refs[name] {
			ups = append(ups, gitexec.RefUpdate{Name: name, Old: have[name], New: snap.Refs[name]})
		}
	}
	return n.updateRefs(ctx, repoDir, ups, zero)
}

// convergeHead points HEAD where PostgreSQL says (M5.W2), if it doesn't already.
func (n *Node) convergeHead(ctx context.Context, repoDir, head string) error {
	if head == "" {
		return nil
	}
	cur, err := n.cfg.Git.Head(ctx, repoDir)
	if err == nil && cur == head {
		return nil
	}
	return n.cfg.Git.SetHead(ctx, repoDir, head)
}

// maxHaves bounds the have lines a heal sends; past that the sibling just sends more.
const maxHaves = 256

// fetch asks sibling's upload-pack for wants (design §7 step 2) and indexes the pack into
// repoDir. Nothing references the new objects until converge moves the refs.
func (n *Node) fetch(ctx context.Context, repo transport.RepoID, repoDir string, sibling transport.NodeID, wants, haves []string) error {
	cl, err := n.cfg.Peers.Get(sibling)
	if err != nil {
		return fmt.Errorf("%w: sibling %s: %v", transport.ErrUnavailable, sibling, err)
	}
	var req strings.Builder
	w := pktline.NewWriter(&req)
	for i, oid := range wants {
		if i == 0 {
			_ = w.Line("want %s ofs-delta no-progress", oid)
		} else {
			_ = w.Line("want %s", oid)
		}
	}
	_ = w.Flush()
	for _, oid := range haves[:min(len(haves), maxHaves)] {
		_ = w.Line("have %s", oid)
	}
	_ = w.Line("done")
	rw, err := cl.InternalFetch(ctx, transport.InternalFetchHeader{Repo: repo, Requester: n.cfg.ID})
	if err != nil {
		return err
	}
	defer func() { _ = rw.Close() }()
	if _, err := io.WriteString(rw, req.String()); err != nil {
		return err
	}
	if err := rw.Close(); err != nil { // a half-close: the response stays readable
		return err
	}
	// Without multi_ack, upload-pack answers with ACK or NAK lines, then the pack. Read them
	// unbuffered, up to the pack's signature, so the pack stays in rw for index-pack. There is
	// normally one line, but a repeated have gets a second ACK, so any number are skipped.
	var sig [4]byte
	for {
		if _, err := io.ReadFull(rw, sig[:]); err != nil {
			return fmt.Errorf("%w: fetch from %s: %v", transport.ErrUnavailable, sibling, err)
		}
		if string(sig[:]) == "PACK" {
			break
		}
		line, err := readPktBody(rw, sig)
		switch {
		case err != nil:
			return fmt.Errorf("%w: fetch from %s: %v", transport.ErrUnavailable, sibling, err)
		case strings.HasPrefix(line, "ERR "):
			return fmt.Errorf("%w: sibling %s: %s", transport.ErrConflict, sibling, strings.TrimSpace(line[4:]))
		case !strings.HasPrefix(line, "NAK") && !strings.HasPrefix(line, "ACK "):
			return fmt.Errorf("%w: sibling %s answered %q", transport.ErrConflict, sibling, line)
		}
	}
	if _, err := n.cfg.Git.IndexPack(ctx, repoDir, nil, io.MultiReader(strings.NewReader("PACK"), rw), 0); err != nil {
		return fmt.Errorf("index pack from %s: %w", sibling, err)
	}
	return nil
}

// readPktBody reads the rest of a pkt-line whose length header is hdr.
func readPktBody(r io.Reader, hdr [4]byte) (string, error) {
	size, err := strconv.ParseUint(string(hdr[:]), 16, 16)
	if err != nil || size < 4 {
		return string(hdr[:]), fmt.Errorf("bad pkt-line header %q", hdr)
	}
	b := make([]byte, size-4)
	_, err = io.ReadFull(r, b)
	return string(b), err
}

// InternalFetch implements transport.NodeServer (design §7): a sibling's heal fetches through
// upload-pack, the same path client reads take, but allowed to ask for any object id.
func (n *Node) InternalFetch(ctx context.Context, hdr transport.InternalFetchHeader, rw io.ReadWriter) error {
	if err := n.inject(ctx, true); err != nil {
		return err
	}
	repoDir, err := n.checkedRepo(ctx, hdr.Repo)
	if err != nil {
		return err
	}
	n.activeUploads.Add(1)
	defer n.activeUploads.Add(-1)
	return n.cfg.Git.InternalUploadPack(ctx, repoDir, rw, rw)
}

// SweepIncoming deletes incoming/<txid> for every transaction that is no longer live in
// PostgreSQL (M2.C4). The node only deletes; PostgreSQL decides what is live, and the
// reconciler aborts stuck transactions after txn_ttl. Directories younger than grace are
// kept, so a Prepare that is just starting is never raced.
func (n *Node) SweepIncoming(ctx context.Context, grace time.Duration) (int, error) {
	live, err := n.cfg.Store.LiveTxns(ctx)
	if err != nil {
		return 0, err
	}
	keep := make(map[string]bool, len(live))
	for _, tx := range live {
		keep[tx.String()] = true
	}
	entries, err := os.ReadDir(n.incoming)
	if err != nil {
		return 0, err
	}
	removed := 0
	for _, e := range entries {
		name := e.Name()
		b, err := hex.DecodeString(name)
		if err != nil || len(b) != 16 || keep[name] {
			continue
		}
		info, err := e.Info()
		if err != nil || time.Since(info.ModTime()) < grace {
			continue
		}
		if err := os.RemoveAll(n.txDir(transport.TxID(b))); err != nil {
			return removed, err
		}
		removed++
	}
	if removed > 0 {
		n.cfg.Log.InfoContext(ctx, "swept incoming", "removed", removed)
	}
	return removed, nil
}
