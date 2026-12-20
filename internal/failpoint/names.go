package failpoint

// Every failpoint name. Inject must be called with one of these constants, so a test can never
// enable a point that doesn't exist (gitdblint's failpointname check enforces it).
const (
	// NodeHeartbeat fires before each heartbeat write (design §7.1).
	NodeHeartbeat = "node/heartbeat"
	// NodeControlRPC fires at the start of every control-plane RPC on a node.
	NodeControlRPC = "node/control-rpc"
	// NodeBulkRPC fires at the start of every bulk-plane RPC on a node.
	NodeBulkRPC = "node/bulk-rpc"
	// NodeApplyBeforeCAS fires in Apply after the refs moved and before applied_generation
	// does (F8).
	NodeApplyBeforeCAS = "node/apply-before-cas"
	// NodeMaintBeforePrune fires in the weekly maintenance after the prune guard confirmed
	// the replica is current and before git prune runs (I5, F15).
	NodeMaintBeforePrune = "node/maint-before-prune"
	// NodeBackupBeforeManifest fires in Backup after the bundle is uploaded and before its
	// manifest, the commit marker, is (F17).
	NodeBackupBeforeManifest = "node/backup-before-manifest"
	// NodeComputeAfterWrite fires in Compute after the write's objects are built in the
	// scratch quarantine and before the result is sent: the compute node failing there
	// (F36) leaves nothing behind.
	NodeComputeAfterWrite = "node/compute/after-write"

	// The router's write path (design §5.1), one point before and after each step.
	RouterBeforePrepare = "router/before-prepare"
	RouterAfterPrepared = "router/after-prepared"
	RouterBeforePromote = "router/before-promote"
	RouterAfterPromote  = "router/after-promote"
	RouterBeforeCommit  = "router/before-commit"
	RouterAfterCommit   = "router/after-commit"
	RouterAfterApply    = "router/after-apply"
	// RouterCommitNoOrg makes the CAS run under an org context matching no row (F33).
	RouterCommitNoOrg = "router/commit-no-org"
	// RouterCommitLostAck fails the commit after PostgreSQL committed it, as a connection
	// lost between COMMIT and its acknowledgement would (F12).
	RouterCommitLostAck = "router/commit-lost-ack"
	// RouterCommitLostBefore fails the commit transaction just before COMMIT (F12).
	RouterCommitLostBefore = "router/commit-lost-before"
	// RouterAuthzListen fires before the router (re)connects its LISTEN gitdb_authz; an error
	// keeps it disconnected, so notifications are missed (F31).
	RouterAuthzListen = "router/authz-listen"
	// RouterAPIAfterCompute fires in a public API write after the compute node answered and
	// before the push path starts (F37).
	RouterAPIAfterCompute = "router/api/after-compute"
)

// Names lists every failpoint, for the admin endpoint and for validating GITDB_FAILPOINTS.
var Names = []string{
	NodeHeartbeat, NodeControlRPC, NodeBulkRPC, NodeApplyBeforeCAS, NodeMaintBeforePrune, NodeBackupBeforeManifest,
	NodeComputeAfterWrite,
	RouterBeforePrepare, RouterAfterPrepared, RouterBeforePromote, RouterAfterPromote,
	RouterBeforeCommit, RouterAfterCommit, RouterAfterApply, RouterCommitNoOrg,
	RouterCommitLostAck, RouterCommitLostBefore, RouterAuthzListen, RouterAPIAfterCompute,
}
