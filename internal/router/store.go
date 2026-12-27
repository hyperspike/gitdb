package router

import (
	"context"
	"errors"
	"time"

	"github.com/hyperspike/gitdb/internal/auth"
	"github.com/hyperspike/gitdb/internal/reflog"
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
	// Pool is the repo's fork network's pool (M3.M2); 0 is none.
	Pool int64
	// SigningMode is the repo's org's signing_mode (M6.G1); empty keeps the nodes'.
	SigningMode string
	// SigningFormat is the org's signing_format (ssh, openpgp); empty keeps the nodes'.
	SigningFormat string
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
	// Via is "git" (the default) or "api"; IdempotencyKey is an API write's key.
	Via            string
	IdempotencyKey string
	// PullRequest is recorded in ref_log.pull_request (M6.H1).
	PullRequest *transport.PullRequest
	// Authorized: the AuthzProvider re-checked access just now (M5.A1), so PostgreSQL's
	// grants, which the forge doesn't keep, aren't consulted.
	Authorized bool
}

// HeadRequest is SetHead's commit (M5.W2): HEAD moves to Head, which must be an existing
// branch, in a generation of its own. Expected, when set, is where HEAD must point now.
type HeadRequest struct {
	Repo           Repo
	Principal      *auth.Principal
	Head, Expected string
	IdempotencyKey string
	// Authorized is CommitRequest.Authorized.
	Authorized bool
}

// KeyedWrite is the API write committed with an idempotency key: its generation and the
// refs it changed (HEAD for SetHead).
type KeyedWrite struct {
	Generation transport.Generation
	Refs       []string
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
	// ErrHeadMoved: SetHead's expected head didn't match.
	ErrHeadMoved = errors.New("router: HEAD moved")
	// ErrNoBranch: SetHead's branch doesn't exist.
	ErrNoBranch = errors.New("router: no such branch")
)

// Store is the router's PostgreSQL access. Every tenant read and write runs in SecureTx with
// the repo's org (design §11.7).
type Store interface {
	ResolveRepo(ctx context.Context, path string) (Repo, error)
	// Refs returns the repo's refs and the generation they are at, read together.
	Refs(ctx context.Context, repo Repo) (transport.Generation, []Ref, error)
	// Replicas returns the repo's replicas and the current repos.generation.
	Replicas(ctx context.Context, repo Repo) (transport.Generation, []Replica, error)
	// ImportScan reports the secret scans of repo's imports.
	ImportScan(ctx context.Context, repo Repo) (ImportScan, error)
	BeginTxn(ctx context.Context, repo Repo, tx transport.TxID, routerID string, base transport.Generation, openFor time.Duration) error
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

	// ResolveRepoByID resolves a repo the public API names by id (M5.R1).
	ResolveRepoByID(ctx context.Context, id transport.RepoID) (Repo, error)
	// RefsPage returns refs under any of prefixes (all when empty) whose names sort after
	// after, at most limit of them (0: all), and the generation they are exactly at: one
	// statement reads both, so they come from one snapshot (M5.R4).
	RefsPage(ctx context.Context, repo Repo, prefixes []string, after string, limit int) (transport.Generation, []Ref, error)
	// RefLogAfter returns the ref updates committed after generation gen, oldest first, or
	// ErrTooFarBack when there are more than limit generations of them.
	RefLogAfter(ctx context.Context, repo Repo, gen transport.Generation, limit int) ([]GenerationUpdates, error)

	// OrgByName returns the id of the org named name, or ErrNotFound.
	OrgByName(ctx context.Context, name string) (int64, error)
	// OrgAdmin tells whether p administers org (site admins included; scoped credentials
	// never do).
	OrgAdmin(ctx context.Context, p *auth.Principal, org int64) (bool, error)
	// EventHorizon returns the oldest running transaction id: every transaction below it
	// has finished, so the ref_log rows below it are final (M5.E1).
	EventHorizon(ctx context.Context) (uint64, error)
	// RefEvents returns the ref_log rows of q's scope with Lo <= xid < Hi and seq > After, in
	// seq order, at most Limit of them. A query of every org by someone who isn't a site
	// admin is ErrForbidden.
	RefEvents(ctx context.Context, q EventQuery) ([]RefEvent, error)
	// SetHead commits a HEAD change (M5.W2) and returns its generation; HEAD already at
	// req.Head commits nothing and returns the current generation.
	SetHead(ctx context.Context, req HeadRequest) (transport.Generation, error)
	// KeyedWrite finds the newest API write on repo committed with key; ok is false if none.
	KeyedWrite(ctx context.Context, repo Repo, key string) (w KeyedWrite, ok bool, err error)
	// ActingFor resolves the user actor acts for (M5.A3): ErrForbidden if actor lacks act_as,
	// ErrNotFound if there is no such active user.
	ActingFor(ctx context.Context, actor *auth.Principal, user string) (int64, error)
	// ForgeService says whether p holds act_as: the forge, the only writer of the reserved
	// ref namespaces when no AuthzProvider decides (M5.M1).
	ForgeService(ctx context.Context, p *auth.Principal) (bool, error)

	// RecordGitAccess writes git access records (M5.E2), every org's, in one statement.
	RecordGitAccess(ctx context.Context, recs []GitAccess) error
	// GitAccessEvents is RefEvents for git_access: q's scope, Lo <= xid < Hi, id > After, in
	// id order. Every org's needs a site admin (ErrForbidden).
	GitAccessEvents(ctx context.Context, q EventQuery) ([]GitAccess, error)
	// GitAccessPruned returns the highest xid retention has deleted: a cursor whose Lo is at
	// or below it has lost records.
	GitAccessPruned(ctx context.Context) (uint64, error)
	// ListGitAccess returns q's records newest (highest id) first. Every org's needs a site
	// admin (ErrForbidden).
	ListGitAccess(ctx context.Context, q GitAccessQuery) ([]GitAccess, error)
}

// GitAccess is one git_access row (M5.E2): one upload-pack exchange, or one refusal. Org and
// Repo are 0 for a refusal before the path resolved.
type GitAccess struct {
	ID          int64
	At          time.Time
	Org         int64
	Repo        transport.RepoID
	RepoPath    string
	Principal   int64
	Credential  int64
	AuthMethod  string
	ActingFor   int64
	Transport   string
	Service     string
	Kind        string
	Wants       int32
	Haves       int32
	Shallow     bool
	Filter      bool
	BytesIn     int64
	BytesOut    int64
	Duration    time.Duration
	Outcome     string
	Reason      string
	Detail      string
	Ref         string
	ClientIP    string
	UserAgent   string
	GitProtocol string
	Node        string
	TraceID     string
}

// GitAccessQuery selects git_access rows for ListGitAccess. Repo set reads that repo (Org
// must be its org); Org alone, that org; neither, every org, for Actor if a site admin. Zero
// values filter nothing; Before keeps ids below it.
type GitAccessQuery struct {
	Org          int64
	Repo         transport.RepoID
	Actor        *auth.Principal
	Principal    int64
	Since, Until time.Time
	Outcome      string
	Before       int64
	Limit        int
}

// EventQuery selects ref_log rows for the event stream (M5.E1). Repo set reads that repo
// (Org must be its org); Org alone, that org; neither, every org, for Actor if a site admin.
type EventQuery struct {
	Org    int64
	Repo   transport.RepoID
	Actor  *auth.Principal
	Lo, Hi uint64
	After  int64
	Limit  int
}

// RefEvent is one ref_log row.
type RefEvent struct {
	Seq         int64
	Repo        transport.RepoID
	Org         int64
	Generation  transport.Generation
	TxID        string
	Updates     []reflog.Update
	Principal   int64
	AuthMethod  string
	CommittedAt time.Time
	// Via is "git" or "api"; IdempotencyKey is an API write's key.
	Via            string
	IdempotencyKey string
	// ActingFor is the user a service acted for (M5.A3), 0 when none.
	ActingFor int64
}

// GenerationUpdates is one ref_log row's updates.
type GenerationUpdates struct {
	Generation transport.Generation
	Updates    []reflog.Update
}

// ErrTooFarBack is more history than the caller allows.
var ErrTooFarBack = errors.New("router: too many generations back")

// ImportScan is how the secret scans of a repo's imports stand (gitdb.import_scan).
type ImportScan struct {
	Jobs, Pending int64
	// Attempts, LastError and NextAttempt are the pending scan's that failed most often.
	Attempts    int32
	LastError   string
	NextAttempt time.Time
	// LiveTokens counts gitdb credentials in the repo that are still valid.
	LiveTokens int64
	Rules      []ImportScanRule
}

// ImportScanRule counts one rule's findings.
type ImportScanRule struct {
	Rule     string `json:"rule"`
	Category string `json:"category"`
	Findings int64  `json:"findings"`
}

// InstanceReadOnlyError is the CAS's refusal while gitdb is read-only (migration 0046).
type InstanceReadOnlyError struct{ Reason string }

func (e *InstanceReadOnlyError) Error() string { return "router: gitdb is read-only: " + e.Reason }
