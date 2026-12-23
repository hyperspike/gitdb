package transport

import (
	"context"
	"encoding/hex"
	"errors"
	"io"

	"google.golang.org/grpc"
)

// NodeID names a storage node (nodes.id).
type NodeID string

// RepoID is repos.id.
type RepoID int64

// Generation is a repo's committed generation (repos.generation).
type Generation int64

// TxID is a push transaction id (txns.id), a UUID.
type TxID [16]byte

func (t TxID) String() string { return hex.EncodeToString(t[:]) }

// Command is one ref update. A nil Old or New is git's zero OID: create or delete.
type Command struct {
	Name     string
	Old, New []byte
}

// PrepareHeader starts a Prepare stream (design §5.1 step 4).
type PrepareHeader struct {
	Repo         RepoID
	Tx           TxID
	Commands     []Command
	ObjectFormat string // "sha1" or "sha256"
	MaxInputSize int64
	Import       bool // an import: mirror_max_input_size bounds the pack
}

// Prepared is a node's PREPARED reply: the hash and size of the bytes it received.
type Prepared struct {
	SHA256 []byte
	Size   int64
}

// TxnState is a transaction's state on one node.
type TxnState int

// Transaction states on a node.
const (
	TxnUnknown TxnState = iota + 1 // no quarantine: never prepared, aborted or swept
	TxnPrepared
	TxnPromoted
	TxnAborted
)

// HookRequest asks the hook runner to check a prepared quarantine (design §5.1 step 5).
type HookRequest struct {
	Repo            RepoID
	Tx              TxID
	Commands        []Command
	BlockForce      []string // refs whose rules block non-fast-forward updates
	ProtectionLevel string   // standard, restricted, regulated
	KnownTips       [][]byte
	PushOptions     []string // the client's push options, for custom hooks (GIT_PUSH_OPTION_*)
	Pusher          int64    // the pusher's principal id
	RepoPath        string   // "org/name", for custom hooks
	Via             string   // "git" or "api" (M5.W1)
	AuthMethod      string   // the pusher's: token, ssh_key, ssh_cert, oidc_session, federated
	ActingFor       int64    // the user a service acted for (M5.A3), 0 when none
	CredentialID    int64    // the pusher's credential, 0 when none
	DeployKey       bool     // that credential is an SSH key scoped to repos
	PullRequest     *PullRequest
	Import          bool // an import: leave the secret scan to the rescan
}

// PullRequest is the forge pull request an API write merges (M6.H1), as the forge checked
// it; nil on pushes.
type PullRequest struct {
	Number           int64  `json:"number"`
	HeadOID          string `json:"head_oid,omitempty"`
	BaseOID          string `json:"base_oid,omitempty"`
	HeadRepositoryID int64  `json:"head_repository_id,omitempty"`
}

// SkipImport is HookResult.SkipReason for an import: its scan is the reconciler's.
const SkipImport = "import"

// HookResult is the hook runner's verdict. No rejections means every command passed.
type HookResult struct {
	Rejections  []HookRejection
	Findings    []SecretFinding
	ScanSkipped bool
	SkipReason  string // max_paths, max_lines, budget or import
}

// HookRejection rejects one ref, or the whole push when Ref is empty.
type HookRejection struct {
	Ref, Reason, Message string
}

// SecretFinding is a secret-scan hit (design §11.9). Never carries the secret.
type SecretFinding struct {
	RuleID      string
	Fingerprint []byte
	BlobOID     []byte
	CommitOID   []byte
	Path        string
	Category    string // credential, generic, pii, export_marker, gitdb_token
	Line        int
	TokenLookup []byte // gitdb_token: sha256(token), the credentials lookup key
}

// ScanRequest asks a node to scan committed objects (the reconciler's rescan, §11.9).
type ScanRequest struct {
	Repo       RepoID
	Generation Generation // the replica must have applied at least this
	Tips       [][]byte
	Exclude    [][]byte
	Full       bool // everything reachable from Tips; Exclude ignored
}

// ScanResult is a rescan's findings.
type ScanResult struct {
	Findings     []SecretFinding
	RulesVersion string
	Scanned      int
}

// PoolSync asks a node to sync a fork network's object pool (design §8.2).
type PoolSync struct {
	Pool         int64
	ObjectFormat string
	// Members are the network's live repos; refs of anyone else are dropped from the pool.
	Members []RepoID
	// Repack also runs the pool's weekly cruft repack and prune.
	Repack bool
	// Partial fetches Members only and drops no one's refs.
	Partial bool
}

// BackupRequest asks a current replica for one encrypted backup bundle (design §9.2). The
// reconciler sealed the DEK (keys.Seal); the node never sees the org's KEK.
type BackupRequest struct {
	Repo         RepoID
	Org          int64
	ObjectFormat string
	// Generation is the generation the bundle is of; the replica must be at it.
	Generation Generation
	Kind       string // "full" or "incremental"
	// Base and Exclude, for an incremental: the previous backup's generation and tips.
	Base    Generation
	Exclude []string
	// DEK and Header are the bundle's data key and envelope header, from keys.Seal.
	DEK, Header []byte
}

// BackupResult is an uploaded bundle.
type BackupResult struct {
	Key    string   // the bundle's object key; its manifest is Key + ".manifest.json"
	Tips   []string // the bundle's distinct ref targets, for the next incremental
	Refs   int
	SHA256 []byte // of the ciphertext
	Bytes  int64
}

// RestoreBundle is one bundle of a backup chain: a short-lived URL to download it from (nodes
// hold no read credentials, design §9.1) and the key and associated data to decrypt it with.
type RestoreBundle struct {
	URL      string
	DEK, AAD []byte
}

// RestoreRequest asks a replica to download and decrypt a backup chain, full bundle first
// (design §9.2). Without Verify it indexes the packs into Tx's quarantine, as Prepare does,
// for Promote; with Verify it builds a scratch repo, runs fsck and removes it again.
type RestoreRequest struct {
	Repo         RepoID
	Tx           TxID
	ObjectFormat string
	Bundles      []RestoreBundle
	Verify       bool
	// Rebuild stages into a fresh repo (created if missing, refused if it has refs), and
	// Promote then sets the repo's refs to the chain's, so the commit's Apply finds them in
	// place: a replica lost with every other one (M4.G1).
	Rebuild bool
}

// BundleRef is a ref in a bundle header.
type BundleRef struct {
	Name   string
	Target string // hex
}

// RestoreResult is the refs of the chain's last bundle: the repo's refs at the backup.
type RestoreResult struct {
	Refs []BundleRef
}

// MaintenanceTask is one maintenance job (design §8).
type MaintenanceTask int

// Maintenance tasks.
const (
	MaintGeometricRepack MaintenanceTask = iota + 1
	MaintFullRepack
	MaintCommitGraph
	MaintPrune
	MaintPackRefs
)

// UploadPackHeader starts an UploadPack stream (design §6).
type UploadPackHeader struct {
	Repo          RepoID
	GitProtocol   string // the client's GIT_PROTOCOL, e.g. "version=2"
	MinGeneration Generation
	// AdvertiseRefs serves the advertisement only (upload-pack --advertise-refs), for the
	// smart-HTTP info/refs request.
	AdvertiseRefs bool
	// Stateful runs one upload-pack for the whole stream rather than one --stateless-rpc
	// exchange: protocol v0 over SSH, where negotiation happens on one connection (M3.S1).
	// Protocol v2 is never stateful; the router splits it into stateless exchanges.
	Stateful bool
}

// InternalFetchHeader starts an InternalFetch stream (design §7).
type InternalFetchHeader struct {
	Repo        RepoID
	GitProtocol string
	Requester   NodeID
}

// NodeClient is everything callers need from a storage node (design §10.2). Implementations:
// grpc (v1), and the faulty decorator for tests. Router, reconciler and node code depend on
// this, never on gRPC types.
//
// Control-plane calls are small, idempotent and fenced by txid or generation: a duplicate
// returns the same result. Bulk-plane calls are raw byte streams.
type NodeClient interface {
	ID() NodeID

	Promote(ctx context.Context, repo RepoID, tx TxID) error
	Abort(ctx context.Context, repo RepoID, tx TxID) error
	Apply(ctx context.Context, repo RepoID, gen Generation) (Generation, error)
	Heal(ctx context.Context, repo RepoID, target Generation, sibling NodeID) (Generation, error)
	RunHooks(ctx context.Context, req HookRequest) (HookResult, error)
	CreateRepo(ctx context.Context, repo RepoID, objectFormat string, pool int64) error
	RunMaintenance(ctx context.Context, repo RepoID, task MaintenanceTask, gen Generation) error
	ScanRepo(ctx context.Context, req ScanRequest) (ScanResult, error)
	SyncPool(ctx context.Context, req PoolSync) (int, error)
	LeavePool(ctx context.Context, repo RepoID) error
	DeleteRepo(ctx context.Context, repo RepoID) error
	DeletePool(ctx context.Context, pool int64) error
	Backup(ctx context.Context, req BackupRequest) (BackupResult, error)
	Restore(ctx context.Context, req RestoreRequest) (RestoreResult, error)

	// Prepare opens a pack stream. Write or WriteChunk the pack, then CloseAndVerify.
	Prepare(ctx context.Context, hdr PrepareHeader) (PackWriter, error)
	UploadPack(ctx context.Context, hdr UploadPackHeader) (io.ReadWriteCloser, error)
	InternalFetch(ctx context.Context, hdr InternalFetchHeader) (io.ReadWriteCloser, error)

	// Reads is a connection to the node's read listener, which serves the public git API's
	// reads (gitdb.git.v1, M5.R1). The router forwards those requests as they are, so this
	// is a gRPC connection rather than methods. ErrUnavailable if the node has none.
	Reads() (grpc.ClientConnInterface, error)

	// Close releases the client's connections.
	Close() error
}

// Chunk is a reference-counted, pooled buffer (implemented by internal/tee). A transport that
// takes a reference releases it once the bytes have been sent, so a chunk is never copied per
// replica.
type Chunk interface {
	Bytes() []byte
	Retain()
	Release()
}

// PackWriter streams a pack to one node.
type PackWriter interface {
	// Write sends a copy of p.
	io.Writer
	// WriteChunk sends c without copying. It takes its own reference and releases it when the
	// bytes have left the process (or the stream fails); the caller keeps its reference.
	WriteChunk(c Chunk) error
	// CloseAndVerify ends the stream and waits for the node's verdict.
	CloseAndVerify() (Prepared, error)
	// Abort cancels the stream; the node discards the quarantine.
	Abort()
}

// NodeServer is what a storage node implements; transport/grpc serves it on the node's two
// listeners. Control methods return the node's resulting state so that duplicates succeed.
type NodeServer interface {
	Promote(ctx context.Context, repo RepoID, tx TxID) (TxnState, error)
	Abort(ctx context.Context, repo RepoID, tx TxID) (TxnState, error)
	Apply(ctx context.Context, repo RepoID, gen Generation) (Generation, error)
	Heal(ctx context.Context, repo RepoID, target Generation, sibling NodeID) (Generation, error)
	RunHooks(ctx context.Context, req HookRequest) (HookResult, error)
	CreateRepo(ctx context.Context, repo RepoID, objectFormat string, pool int64) (Generation, error)
	RunMaintenance(ctx context.Context, repo RepoID, task MaintenanceTask, gen Generation) (Generation, error)
	ScanRepo(ctx context.Context, req ScanRequest) (ScanResult, error)
	// SyncPool brings a fork network's pool up to its members' refs (design §8.2) and
	// returns how many members were on this node.
	SyncPool(ctx context.Context, req PoolSync) (int, error)
	// LeavePool gives a pool member a full local copy and unlinks it (design §8.2).
	LeavePool(ctx context.Context, repo RepoID) error
	// DeleteRepo removes a repo's data; a missing repo is not an error (design §11.10).
	DeleteRepo(ctx context.Context, repo RepoID) error
	// DeletePool removes a pool no live member uses; a missing pool is not an error.
	DeletePool(ctx context.Context, pool int64) error
	// Backup writes an encrypted bundle and its manifest to object storage (design §9.2).
	Backup(ctx context.Context, req BackupRequest) (BackupResult, error)
	// Restore downloads, decrypts and indexes a backup chain (design §9.2).
	Restore(ctx context.Context, req RestoreRequest) (RestoreResult, error)

	// Prepare consumes the pack from body and returns PREPARED.
	Prepare(ctx context.Context, hdr PrepareHeader, body io.Reader) (Prepared, error)
	// UploadPack and InternalFetch serve a git protocol exchange over rw.
	UploadPack(ctx context.Context, hdr UploadPackHeader, rw io.ReadWriter) error
	InternalFetch(ctx context.Context, hdr InternalFetchHeader, rw io.ReadWriter) error
}

// Errors common to every transport. Callers test with errors.Is.
var (
	// ErrUnavailable means the node could not be reached or didn't answer in time. Retry on
	// another node, or later.
	ErrUnavailable = errors.New("transport: node unavailable")
	// ErrUnknownNode means the registry has no client for the node.
	ErrUnknownNode = errors.New("transport: unknown node")
	// ErrRepoNotFound means the node doesn't hold the repo.
	ErrRepoNotFound = errors.New("transport: repo not on node")
	// ErrConflict means the node's state doesn't allow the call: local refs match neither
	// side of an Apply, the replica is behind, or the txid isn't prepared. The reconciler
	// resolves it (heal); retrying the same call won't.
	ErrConflict = errors.New("transport: node state conflict")
	// ErrRejected means the input is invalid: a corrupt or incomplete pack, or a repeated
	// Prepare whose bytes differ.
	ErrRejected = errors.New("transport: rejected")
)
