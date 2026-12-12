package router

import (
	"context"
	"errors"
	"time"

	"github.com/hyperspike/gitdb/internal/auth"
	"github.com/hyperspike/gitdb/internal/transport"
)

// Repo is a repo as the router sees it.
type Repo struct {
	ID           transport.RepoID
	Org          int64
	Path         string
	ObjectFormat string
	Generation   transport.Generation
	Head         string
	ReadOnly     bool
	PublicRead   bool
	Tier         string
	// ProtectionLevel is standard, restricted or regulated (design §11.6).
	ProtectionLevel string
	// WriteQuorum raises the cluster's write_quorum for this repo (F14); 0 doesn't.
	WriteQuorum int
}

// Ref is one ref in PostgreSQL.
type Ref struct {
	Name   string
	Target []byte
}

// Replica is one replica of a repo, with its node's liveness.
type Replica struct {
	Node    transport.NodeID
	State   string
	Applied transport.Generation
	// HeartbeatAge is now() - last_heartbeat, computed by PostgreSQL, whose clock stamped the
	// heartbeat; comparing it with this host's clock would add clock skew.
	HeartbeatAge      time.Duration
	NodeState         string
	ActiveUploadPacks int32
	BulkQueueDepth    int32
}

// RefRule is a ref rule that applies to a repo: its own or its org's (design §11.3).
type RefRule struct {
	Pattern     string
	BlockForce  bool
	BlockDelete bool
	MinRole     auth.Role
	AdminBypass bool
}

// CommitCommand is one ref command for the CAS. A nil Old means create, a nil New delete.
type CommitCommand struct {
	Name     string
	Old, New []byte
}

// CommitRequest is the §4.1 CAS transaction's input.
type CommitRequest struct {
	Repo      Repo
	Tx        transport.TxID
	Principal *auth.Principal
	Commands  []CommitCommand
	Atomic    bool
	// Secrets is the secret scan's outcome, committed with the refs (design §11.9).
	Secrets SecretOutcome
}

// CommitResult says what the CAS did. Generation is 0 when nothing was accepted.
type CommitResult struct {
	Generation transport.Generation
	// Stale marks each command whose old value didn't match (ng "stale info").
	Stale []bool
}

// Store errors.
var (
	// ErrNotFound: no such org or repo.
	ErrNotFound = errors.New("router: not found")
	// ErrBypassApprovalUsed: a concurrent push consumed the secret-scan bypass approval.
	ErrBypassApprovalUsed = errors.New("router: bypass approval already used")
	// ErrForbidden: the commit-time access re-check failed (design §11.4).
	ErrForbidden = errors.New("router: access revoked")
	// ErrReadOnly: the repo is read-only.
	ErrReadOnly = errors.New("router: repo is read-only")
	// ErrNoOrgContext: the repo row wasn't visible under the org context at commit. Always
	// an internal error, never "not found" or "stale" (F33, design §11.7).
	ErrNoOrgContext = errors.New("router: repo row missing under org context")
)

// Store is the router's PostgreSQL access. Every tenant read and write runs in SecureTx with
// the repo's org (design §11.7).
type Store interface {
	ResolveRepo(ctx context.Context, path string) (Repo, error)
	// Refs returns the repo's refs and the generation they are at, read together.
	Refs(ctx context.Context, repo Repo) (transport.Generation, []Ref, error)
	// Replicas returns the repo's replicas and the current repos.generation.
	Replicas(ctx context.Context, repo Repo) (transport.Generation, []Replica, error)
	BeginTxn(ctx context.Context, repo Repo, tx transport.TxID, routerID string, base transport.Generation) error
	MarkPromoted(ctx context.Context, repo Repo, tx transport.TxID, nodes []transport.NodeID) error
	// FinishTxn closes a txn that didn't commit: state is "aborted" or "rejected".
	FinishTxn(ctx context.Context, repo Repo, tx transport.TxID, state string) error
	Commit(ctx context.Context, req CommitRequest) (CommitResult, error)
	// RefRules returns the ref rules on the repo and on its org.
	RefRules(ctx context.Context, repo Repo) ([]RefRule, error)
	// LeakedCredential returns the live credential whose lookup key is lookup, or 0.
	LeakedCredential(ctx context.Context, lookup []byte) (int64, error)
	// CheckBypassApproval tells whether approval is an unused, unexpired bypass approval
	// for repo from someone other than pusher. The commit consumes it.
	CheckBypassApproval(ctx context.Context, repo Repo, pusher int64, approval string) (bool, error)
	// RecordBlockedFindings stores the findings of a push the scan blocked.
	RecordBlockedFindings(ctx context.Context, repo Repo, tx transport.TxID, pusher int64, findings []Finding) error
}
