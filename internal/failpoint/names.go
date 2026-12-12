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
)

// Names lists every failpoint, for the admin endpoint and for validating GITDB_FAILPOINTS.
var Names = []string{NodeHeartbeat, NodeControlRPC, NodeBulkRPC}
