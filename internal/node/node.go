package node

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sync/semaphore"

	"github.com/hyperspike/gitdb/internal/failpoint"
	"github.com/hyperspike/gitdb/internal/gitexec"
	"github.com/hyperspike/gitdb/internal/objstore"
	"github.com/hyperspike/gitdb/internal/pktline"
	"github.com/hyperspike/gitdb/internal/reflog"
	"github.com/hyperspike/gitdb/internal/scan"
	"github.com/hyperspike/gitdb/internal/transport"
)

// Store is what the node reads from and writes to PostgreSQL. The node runs as its own login
// node_<id>, so RLS limits writes to its own replica rows (design §11.7).
type Store interface {
	// RefLog returns the updates committed at generation gen.
	RefLog(ctx context.Context, repo transport.RepoID, gen transport.Generation) ([]reflog.Update, error)
	// Applied returns this node's applied_generation for repo.
	Applied(ctx context.Context, repo transport.RepoID) (transport.Generation, error)
	// CASApplied moves applied_generation from → to, reporting whether the row matched.
	CASApplied(ctx context.Context, repo transport.RepoID, from, to transport.Generation) (bool, error)
	// Snapshot returns PostgreSQL's refs (name to hex id) and generation for repo, read in
	// one statement, and the repo's object format (design §7 step 3).
	Snapshot(ctx context.Context, repo transport.RepoID) (Snapshot, error)
	// LiveTxns returns the transactions still preparing or promoted (M2.C4).
	LiveTxns(ctx context.Context) ([]transport.TxID, error)
	// HealSources returns the repo's other healthy replicas, furthest ahead first.
	HealSources(ctx context.Context, repo transport.RepoID) ([]transport.NodeID, error)
	// PruneGuard returns this node's applied_generation for repo and the repo's generation,
	// read in one statement (I5).
	PruneGuard(ctx context.Context, repo transport.RepoID) (applied, generation transport.Generation, err error)
	// HeldReplicas lists the repos this node has applied a generation of (F13).
	HeldReplicas(ctx context.Context) ([]transport.RepoID, error)
	// SetReplicasLost stamps this node's replicas of missing as lost and clears the stamp on
	// its others (CheckReplicas).
	SetReplicasLost(ctx context.Context, missing []transport.RepoID) error
	// SetReplicaBytes records this node's replica's size on disk (migration 0024), which the
	// reconciler's space moves go by.
	SetReplicaBytes(ctx context.Context, repo transport.RepoID, bytes int64) error
}

// Snapshot is PostgreSQL's view of a repo at one generation.
type Snapshot struct {
	Generation   transport.Generation
	ObjectFormat string
	// PoolID is the repo's fork network pool (design §8.2), 0 for none.
	PoolID int64
	// Head is the ref HEAD points to.
	Head string
	// Incarnation is repos.incarnation (migration 0048): which repo, of any that had this id,
	// a directory must belong to.
	Incarnation string
	Refs        map[string]string
}

// Peers gives the node a client for a sibling node, for healing; *transport.Registry
// satisfies it.
type Peers interface {
	Get(id transport.NodeID) (transport.NodeClient, error)
}

// Config configures a Node.
type Config struct {
	// OnScan, when set, is told each push's secret scan: its duration, skip reason ("" when
	// it ran to the end) and finding count, for the metrics (design §13).
	OnScan  func(took time.Duration, skipped string, findings int)
	ID      transport.NodeID
	DataDir string
	Git     *gitexec.Runner
	Store   Store
	Log     *slog.Logger
	// PrepareWorkers bounds concurrent Prepares (prepare_workers_per_disk). Extra streams
	// wait before reading, so gRPC flow control pushes back on the router.
	PrepareWorkers int
	// MaxInputSize caps one pack (max_pack_input_size) unless the header sets a lower one.
	MaxInputSize int64
	// MirrorMaxInputSize caps an import's pack instead (mirror_max_input_size).
	MirrorMaxInputSize int64
	// Peers dials sibling nodes for Heal. Without it, Heal fails with ErrUnavailable.
	Peers Peers
	// Policy is the operator's custom hook (policy_hook_addr); nil runs none.
	Policy PolicyHook
	// Scanner is the secret scanner (design §11.9); nil scans nothing.
	Scanner *scan.Scanner
	// Maint configures maintenance (design §8.1).
	Maint MaintConfig
	// Objects is object storage for backups (design §9); nil refuses Backup. Nodes get
	// put-only credentials (§9.1).
	Objects objstore.Store
}

// Node is the storage node: it implements transport.NodeServer over git repos on local disk
// (design §3, §5.1).
type Node struct {
	cfg      Config
	repos    string
	pools    string
	incoming string
	prepare  *semaphore.Weighted
	locks    keyedMutex
	maint    *maintSched

	activeUploads atomic.Int32
	waiting       atomic.Int32
	missing       atomic.Int64 // replicas the last CheckReplicas found missing
	// recovered holds the repos restart recovery has checked in this process (M2.L3).
	recovered sync.Map
}

var _ transport.NodeServer = (*Node)(nil)

// New creates the node's directories and returns it.
func New(cfg Config) (*Node, error) {
	if cfg.PrepareWorkers <= 0 {
		cfg.PrepareWorkers = 4
	}
	cfg.Maint.defaults()
	n := &Node{
		cfg:      cfg,
		repos:    filepath.Join(cfg.DataDir, "repos"),
		pools:    filepath.Join(cfg.DataDir, "pools"),
		incoming: filepath.Join(cfg.DataDir, "incoming"),
		prepare:  semaphore.NewWeighted(int64(cfg.PrepareWorkers)),
		locks:    keyedMutex{m: map[transport.RepoID]*lockEntry{}},
		maint:    newMaintSched(cfg.Maint.Workers),
	}
	for _, d := range []string{n.repos, n.pools, n.incoming} {
		if err := os.MkdirAll(d, 0o750); err != nil {
			return nil, fmt.Errorf("node: %w", err)
		}
	}
	return n, nil
}

// Load reports the node's advisory load for heartbeats (design §7.1).
func (n *Node) Load() (active, queued int32) { return n.activeUploads.Load(), n.waiting.Load() }

// QuarantineBytes is the size of incoming/: every txn's quarantined pack and record, and
// restore tests' scratch repos (design §13). Files that vanish during the walk are skipped.
func (n *Node) QuarantineBytes() int64 {
	var total int64
	_ = filepath.WalkDir(n.incoming, func(_ string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil //nolint:nilerr // a txn finished under us
		}
		if d.Type().IsRegular() {
			if info, err := d.Info(); err == nil {
				total += info.Size()
			}
		}
		return nil
	})
	return total
}

// RepoDir is where a repo lives: repos/<repo_id % 256 as two hex digits>/<repo_id>.git.
func (n *Node) RepoDir(repo transport.RepoID) string {
	return filepath.Join(n.repos, fmt.Sprintf("%02x", uint64(repo)%256), fmt.Sprintf("%d.git", repo)) // #nosec G115 -- ids are positive
}

// RepoPath is where a node with dataDir keeps repo, for tools that read a node's disk.
func RepoPath(dataDir string, repo transport.RepoID) string {
	return (&Node{repos: filepath.Join(dataDir, "repos")}).RepoDir(repo)
}

func (n *Node) txDir(tx transport.TxID) string { return filepath.Join(n.incoming, tx.String()) }

func (n *Node) inject(ctx context.Context, bulk bool) error {
	ctx = failpoint.WithScope(ctx, string(n.cfg.ID))
	if bulk {
		return failpoint.Inject(ctx, failpoint.NodeBulkRPC)
	}
	return failpoint.Inject(ctx, failpoint.NodeControlRPC)
}

// repoConfig is set on every repo (design §6, M1.N2). core.fsync is also pinned per
// invocation by gitexec; this copy is for anyone running git by hand on the node.
var repoConfig = [][2]string{
	{"uploadpack.allowAnySHA1InWant", "false"},
	{"uploadpack.allowReachableSHA1InWant", "false"},
	{"uploadpack.allowTipSHA1InWant", "false"},
	{"pack.useBitmaps", "true"},
	{"repack.writeBitmaps", "true"},
	{"receive.fsckObjects", "true"},
	{"transfer.fsckObjects", "true"},
	{"core.fsync", "all"},
	{"core.fsyncMethod", "fsync"},
	{"gc.auto", "0"},
}

// CreateRepo implements transport.NodeServer. It is idempotent for the same format. With a
// pool, the repo is linked to it, which must already be on this node.
func (n *Node) CreateRepo(ctx context.Context, repo transport.RepoID, objectFormat string, pool int64) (transport.Generation, error) {
	if err := n.inject(ctx, false); err != nil {
		return 0, err
	}
	if objectFormat != "sha1" && objectFormat != "sha256" {
		return 0, fmt.Errorf("%w: object format %q", transport.ErrRejected, objectFormat)
	}
	snap, err := n.cfg.Store.Snapshot(ctx, repo)
	if err != nil {
		return 0, err
	}
	unlock := n.locks.lock(repo)
	defer unlock()
	if err := n.createLocked(ctx, repo, objectFormat, snap.Incarnation); err != nil {
		return 0, err
	}
	if pool > 0 {
		ok, err := n.linkPool(n.RepoDir(repo), pool)
		if err != nil {
			return 0, err
		}
		if !ok {
			return 0, fmt.Errorf("%w: pool %d is not on this node; sync it first", transport.ErrConflict, pool)
		}
	}
	return 0, nil
}

// createLocked creates the repo if it doesn't exist, stamped with incarnation, and checks its
// object format if it does. A directory there that was made for another incarnation, or before
// incarnations, is another repo's: it is quarantined and a new one created. The caller holds
// the repo lock.
func (n *Node) createLocked(ctx context.Context, repo transport.RepoID, objectFormat, incarnation string) error {
	if objectFormat != "sha1" && objectFormat != "sha256" {
		return fmt.Errorf("%w: object format %q", transport.ErrRejected, objectFormat)
	}
	if incarnation == "" {
		return fmt.Errorf("%w: repo %d has no incarnation", transport.ErrRejected, repo)
	}
	dir := n.RepoDir(repo)
	if _, err := os.Stat(dir); err == nil {
		stamp, err := readIncarnation(dir)
		if err != nil {
			return err
		}
		if stamp != incarnation {
			why := "created again for incarnation " + incarnation + ", but stamped " + stamp
			if stamp == "" {
				why = "created again for incarnation " + incarnation + ", but unstamped"
			}
			if err := n.quarantineRepo(ctx, repo, dir, why); err != nil {
				return err
			}
			return n.createLocked(ctx, repo, objectFormat, incarnation)
		}
		got, err := n.cfg.Git.ConfigGet(ctx, dir, "extensions.objectFormat", false)
		if err != nil && !gitexec.IsExit(err, 1) {
			return err
		}
		if got == "" {
			got = "sha1"
		}
		if got != objectFormat {
			return fmt.Errorf("%w: repo %d exists with format %s", transport.ErrConflict, repo, got)
		}
		return nil
	}
	// Build it beside its final name, then rename: a crash never leaves half a repo.
	parent := filepath.Dir(dir)
	if err := os.MkdirAll(parent, 0o750); err != nil {
		return err
	}
	tmp, err := os.MkdirTemp(parent, ".create-")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(tmp) }()
	if err := n.cfg.Git.Init(ctx, tmp, objectFormat); err != nil {
		return err
	}
	for _, kv := range repoConfig {
		if err := n.cfg.Git.ConfigSet(ctx, tmp, kv[0], kv[1]); err != nil {
			return err
		}
	}
	if err := writeIncarnation(tmp, incarnation); err != nil {
		return err
	}
	if err := syncTree(tmp); err != nil {
		return err
	}
	if err := os.Rename(tmp, dir); err != nil {
		return err
	}
	return syncDir(parent)
}

// checkedRepo is repoExists after restart recovery has checked the repo (and its incarnation)
// in this process. Every entry point that reads a repo's refs or objects for a client or a
// sibling goes through it, or calls recoverOnce first. The caller must not hold the repo lock.
func (n *Node) checkedRepo(ctx context.Context, repo transport.RepoID) (string, error) {
	if err := n.recoverOnce(ctx, repo); err != nil {
		return "", err
	}
	return n.repoExists(repo)
}

func (n *Node) repoExists(repo transport.RepoID) (string, error) {
	dir := n.RepoDir(repo)
	if _, err := os.Stat(dir); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", fmt.Errorf("%w: %d", transport.ErrRepoNotFound, repo)
		}
		return "", err
	}
	return dir, nil
}

// txRecord is incoming/<txid>/txn.json, the node's durable record of a transaction.
type txRecord struct {
	Repo   transport.RepoID   `json:"repo"`
	State  transport.TxnState `json:"state"`
	SHA256 string             `json:"sha256"`
	Size   int64              `json:"size"`
	Pack   string             `json:"pack,omitempty"` // pack-<hash>, empty for a push without objects
	// Packs are a restore's further packs, one per bundle after the first (M4.B2).
	Packs []string `json:"packs,omitempty"`
	// Restore is a restore txn's refs, from its last bundle.
	Restore []transport.BundleRef `json:"restore,omitempty"`
	// Rebuild is a restore into a lost replica: Promote also sets the refs to Restore's.
	Rebuild bool `json:"rebuild,omitempty"`
}

func (n *Node) readTx(tx transport.TxID) (*txRecord, error) {
	b, err := os.ReadFile(filepath.Join(n.txDir(tx), "txn.json"))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var r txRecord
	if err := json.Unmarshal(b, &r); err != nil {
		return nil, fmt.Errorf("node: txn %s: %w", tx, err)
	}
	return &r, nil
}

func (n *Node) writeTx(tx transport.TxID, r *txRecord) error {
	b, err := json.Marshal(r)
	if err != nil {
		return err
	}
	return writeFileSync(filepath.Join(n.txDir(tx), "txn.json"), b)
}

// Prepare implements transport.NodeServer (design §5.1 step 4): index the pack into a
// quarantine, check connectivity, fsync, and report the input's hash.
func (n *Node) Prepare(ctx context.Context, hdr transport.PrepareHeader, body io.Reader) (transport.Prepared, error) {
	if err := n.inject(ctx, true); err != nil {
		return transport.Prepared{}, err
	}
	n.waiting.Add(1)
	err := n.prepare.Acquire(ctx, 1)
	n.waiting.Add(-1)
	if err != nil {
		return transport.Prepared{}, err
	}
	defer n.prepare.Release(1)

	repoDir, err := n.checkedRepo(ctx, hdr.Repo)
	if err != nil {
		return transport.Prepared{}, err
	}
	h := sha256.New()
	counted := &countingReader{r: io.TeeReader(body, h)}

	if prev, err := n.readTx(hdr.Tx); err != nil {
		return transport.Prepared{}, err
	} else if prev != nil {
		// A repeat: the stored result stands if the same bytes arrived again.
		if _, err := io.Copy(io.Discard, counted); err != nil {
			return transport.Prepared{}, err
		}
		if prev.Repo != hdr.Repo || prev.SHA256 != hex.EncodeToString(h.Sum(nil)) {
			return transport.Prepared{}, fmt.Errorf("%w: txn %s was prepared with different input", transport.ErrRejected, hdr.Tx)
		}
		return prepared(prev)
	}

	dir := n.txDir(hdr.Tx)
	if err := os.MkdirAll(filepath.Join(dir, "pack"), 0o750); err != nil {
		return transport.Prepared{}, err
	}
	ok := false
	defer func() {
		if !ok {
			_ = os.RemoveAll(dir)
		}
	}()
	q := n.quarantine(repoDir, hdr.Tx)
	limit := n.cfg.MaxInputSize
	if hdr.Import {
		limit = n.cfg.MirrorMaxInputSize
	}
	if hdr.MaxInputSize > 0 && (limit <= 0 || hdr.MaxInputSize < limit) {
		limit = hdr.MaxInputSize
	}

	rec := &txRecord{Repo: hdr.Repo, State: transport.TxnPrepared}
	// A push that only deletes refs sends no pack.
	first := make([]byte, 1)
	switch k, err := io.ReadFull(counted, first); {
	case errors.Is(err, io.EOF):
	case err != nil:
		return transport.Prepared{}, err
	default:
		in := io.MultiReader(strings.NewReader(string(first[:k])), counted)
		hash, err := n.cfg.Git.IndexPack(ctx, repoDir, q, in, limit)
		if err != nil {
			return transport.Prepared{}, rejected(ctx, err)
		}
		if _, err := io.Copy(io.Discard, counted); err != nil { // trailing bytes still count
			return transport.Prepared{}, err
		}
		rec.Pack = "pack-" + hash
	}
	var tips []string
	for _, c := range hdr.Commands {
		if u := reflog.FromRaw(c.Name, c.Old, c.New); u.New != "" {
			tips = append(tips, u.New)
		}
	}
	if err := n.cfg.Git.CheckConnectivity(ctx, repoDir, q, tips); err != nil {
		return transport.Prepared{}, rejected(ctx, fmt.Errorf("connectivity check: %w", err))
	}
	if err := syncTree(dir); err != nil {
		return transport.Prepared{}, err
	}
	rec.SHA256, rec.Size = hex.EncodeToString(h.Sum(nil)), counted.n
	if err := n.writeTx(hdr.Tx, rec); err != nil {
		return transport.Prepared{}, err
	}
	if err := syncDir(n.incoming); err != nil {
		return transport.Prepared{}, err
	}
	ok = true
	return prepared(rec)
}

func prepared(r *txRecord) (transport.Prepared, error) {
	sum, err := hex.DecodeString(r.SHA256)
	return transport.Prepared{SHA256: sum, Size: r.Size}, err
}

// rejected marks a git failure on bad input as ErrRejected, unless the context ended.
func rejected(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return errors.Join(ctx.Err(), err)
	}
	var ge *gitexec.Error
	if errors.As(err, &ge) {
		return fmt.Errorf("%w: %w", transport.ErrRejected, err)
	}
	return err
}

// Promote implements transport.NodeServer (design §5.1 step 6): move the pack into the repo,
// .pack first and .idx last, because readers find packs through their .idx.
func (n *Node) Promote(ctx context.Context, repo transport.RepoID, tx transport.TxID) (transport.TxnState, error) {
	if err := n.inject(ctx, false); err != nil {
		return 0, err
	}
	if err := n.recoverOnce(ctx, repo); err != nil {
		return 0, err
	}
	unlock := n.locks.lock(repo)
	defer unlock()
	rec, err := n.readTx(tx)
	switch {
	case err != nil:
		return 0, err
	case rec == nil:
		return transport.TxnUnknown, fmt.Errorf("%w: txn %s is not prepared here", transport.ErrConflict, tx)
	case rec.Repo != repo:
		return 0, fmt.Errorf("%w: txn %s belongs to repo %d", transport.ErrConflict, tx, rec.Repo)
	case rec.State == transport.TxnPromoted:
		return transport.TxnPromoted, nil
	}
	repoDir, err := n.repoExists(repo)
	if err != nil {
		return 0, err
	}
	if rec.Pack != "" {
		src, dst := filepath.Join(n.txDir(tx), "pack"), filepath.Join(repoDir, "objects", "pack")
		// A repeat after a crash mid-promote finds some packs moved already.
		for _, pack := range append([]string{rec.Pack}, rec.Packs...) {
			for _, ext := range []string{".pack", ".rev", ".idx"} {
				err := os.Rename(filepath.Join(src, pack+ext), filepath.Join(dst, pack+ext))
				if errors.Is(err, os.ErrNotExist) {
					if _, serr := os.Stat(filepath.Join(dst, pack+ext)); serr == nil || ext == ".rev" {
						err = nil
					}
				}
				if err != nil {
					return 0, fmt.Errorf("node: promote %s: %w", tx, err)
				}
			}
		}
		if err := syncDir(dst); err != nil {
			return 0, err
		}
	}
	if rec.Rebuild {
		if err := n.setRebuiltRefs(ctx, repoDir, rec.Restore); err != nil {
			return 0, fmt.Errorf("node: promote %s: %w", tx, err)
		}
	}
	rec.State = transport.TxnPromoted
	if err := n.writeTx(tx, rec); err != nil {
		return 0, err
	}
	return transport.TxnPromoted, nil
}

// Abort implements transport.NodeServer: delete the quarantine. Promoted objects stay, for
// pruning after prune_grace (design §5.2).
func (n *Node) Abort(ctx context.Context, repo transport.RepoID, tx transport.TxID) (transport.TxnState, error) {
	if err := n.inject(ctx, false); err != nil {
		return 0, err
	}
	unlock := n.locks.lock(repo)
	defer unlock()
	rec, err := n.readTx(tx)
	if err != nil {
		return 0, err
	}
	if rec != nil && rec.State == transport.TxnPromoted {
		return transport.TxnPromoted, nil
	}
	if err := os.RemoveAll(n.txDir(tx)); err != nil {
		return 0, err
	}
	if rec == nil {
		return transport.TxnUnknown, nil
	}
	return transport.TxnAborted, nil
}

// Apply implements transport.NodeServer (design §5.1 step 8): replay ref_log[gen] onto the
// local refs, then advance applied_generation by compare-and-swap.
func (n *Node) Apply(ctx context.Context, repo transport.RepoID, gen transport.Generation) (transport.Generation, error) {
	if err := n.inject(ctx, false); err != nil {
		return 0, err
	}
	if err := n.recoverOnce(ctx, repo); err != nil {
		return 0, err
	}
	unlock := n.locks.lock(repo)
	defer unlock()
	repoDir, err := n.repoExists(repo)
	if err != nil {
		return 0, err
	}
	applied, err := n.cfg.Store.Applied(ctx, repo)
	if err != nil {
		return 0, err
	}
	switch {
	case gen <= applied:
		return applied, nil // already there: fenced, never regresses (I4)
	case gen > applied+1:
		return applied, fmt.Errorf("%w: repo %d is at generation %d, can't apply %d (needs heal)", transport.ErrConflict, repo, applied, gen)
	}
	all, err := n.cfg.Store.RefLog(ctx, repo, gen)
	if err != nil {
		return applied, err
	}
	for _, u := range all {
		if u.IsHead() {
			// SetHead (M5.W2): idempotent, so a retry after a crash just sets it again.
			if err := n.cfg.Git.SetHead(ctx, repoDir, u.Head); err != nil {
				return applied, err
			}
		}
	}
	updates := reflog.Refs(all)
	local, err := n.cfg.Git.ForEachRef(ctx, repoDir)
	if err != nil {
		return applied, err
	}
	have := make(map[string]string, len(local))
	for _, r := range local {
		have[r.Name] = r.OID
	}
	atOld, atNew := true, true
	for _, u := range updates {
		atOld = atOld && have[u.Name] == u.Old
		atNew = atNew && have[u.Name] == u.New
	}
	switch {
	case atNew:
		// A retry after a crash between update-ref and the CAS: only the CAS is left. Also
		// a HEAD change, which has no ref updates.
	case atOld:
		zero := strings.Repeat("0", 40)
		if len(updates) > 0 && (len(updates[0].Old) == 64 || len(updates[0].New) == 64) {
			zero = strings.Repeat("0", 64)
		}
		rus := make([]gitexec.RefUpdate, len(updates))
		for i, u := range updates {
			rus[i] = gitexec.RefUpdate{Name: u.Name, Old: u.Old, New: u.New}
		}
		if err := n.updateRefs(ctx, repoDir, rus, zero); err != nil {
			return applied, err
		}
	default:
		return applied, fmt.Errorf("%w: repo %d local refs match neither side of generation %d (needs heal)", transport.ErrConflict, repo, gen)
	}
	if err := failpoint.Inject(failpoint.WithScope(ctx, string(n.cfg.ID)), failpoint.NodeApplyBeforeCAS); err != nil {
		return applied, err
	}
	ok, err := n.cfg.Store.CASApplied(ctx, repo, gen-1, gen)
	if err != nil {
		return applied, err
	}
	if !ok {
		// Someone else moved it (a heal); report where it is now.
		return n.cfg.Store.Applied(ctx, repo)
	}
	n.touched(repo)
	return gen, nil
}

// UploadPack implements transport.NodeServer (design §6): one stateless-rpc exchange, or with
// hdr.Stateful a whole protocol v0 session over SSH.
func (n *Node) UploadPack(ctx context.Context, hdr transport.UploadPackHeader, rw io.ReadWriter) error {
	if err := n.inject(ctx, true); err != nil {
		return err
	}
	if err := n.recoverOnce(ctx, hdr.Repo); err != nil {
		return err
	}
	repoDir, err := n.repoExists(hdr.Repo)
	if err != nil {
		return err
	}
	if hdr.MinGeneration > 0 {
		applied, err := n.cfg.Store.Applied(ctx, hdr.Repo)
		if err != nil {
			return err
		}
		if applied < hdr.MinGeneration {
			return fmt.Errorf("%w: repo %d is at generation %d, below %d", transport.ErrConflict, hdr.Repo, applied, hdr.MinGeneration)
		}
	}
	n.activeUploads.Add(1)
	defer n.activeUploads.Add(-1)
	if hdr.Stateful {
		// v0 over SSH. upload-pack checks every want against the refs it advertised on this
		// same connection, so F5's reachability check isn't needed; v2 never comes here.
		if strings.Contains(hdr.GitProtocol, "version=2") || hdr.AdvertiseRefs {
			return fmt.Errorf("%w: a stateful upload-pack serves protocol v0 only", transport.ErrRejected)
		}
		return n.cfg.Git.StatefulUploadPack(ctx, repoDir, hdr.GitProtocol, rw, rw)
	}
	var in io.Reader = rw
	if hdr.AdvertiseRefs {
		in = nil
	} else if strings.Contains(hdr.GitProtocol, "version=2") {
		req, err := n.checkV2Fetch(ctx, repoDir, rw)
		if errors.Is(err, errWantRefused) {
			n.cfg.Log.InfoContext(ctx, "refused a fetch of an object no ref reaches", "repo", int64(hdr.Repo))
			w := pktline.NewWriter(rw)
			_ = w.Line("ERR %s\n", err)
			return w.Err()
		}
		if err != nil {
			return err
		}
		in = bytes.NewReader(req)
	}
	return n.cfg.Git.UploadPack(ctx, repoDir, hdr.GitProtocol, hdr.AdvertiseRefs, in, rw)
}

type countingReader struct {
	r io.Reader
	n int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	k, err := c.r.Read(p)
	c.n += int64(k)
	return k, err
}

// keyedMutex is a per-repo lock. Entries are dropped when unused.
type keyedMutex struct {
	mu sync.Mutex
	m  map[transport.RepoID]*lockEntry
}

type lockEntry struct {
	mu   sync.Mutex
	refs int
}

func (k *keyedMutex) lock(id transport.RepoID) func() {
	k.mu.Lock()
	e := k.m[id]
	if e == nil {
		e = &lockEntry{}
		k.m[id] = e
	}
	e.refs++
	k.mu.Unlock()
	e.mu.Lock()
	return func() {
		e.mu.Unlock()
		k.mu.Lock()
		if e.refs--; e.refs == 0 {
			delete(k.m, id)
		}
		k.mu.Unlock()
	}
}
