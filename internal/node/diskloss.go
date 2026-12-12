package node

import (
	"context"
	"errors"
	"fmt"

	"github.com/hyperspike/gitdb/internal/transport"
)

// ErrDiskLost is a node whose data directory lost every repo PostgreSQL says it holds (F13).
var ErrDiskLost = errors.New("node: data directory lost")

// CheckDisk runs before the node registers. If PostgreSQL has this node at a generation of
// repos none of which is on disk, the disk was lost or replaced: serving would advertise
// replicas that are current in PostgreSQL and empty here, which the heal loop never repairs
// because they aren't behind. The node refuses to start instead, so it is marked dead and the
// reconciler re-replicates its repos elsewhere (design §12, F13). Once its replicas are
// retired it starts again, empty. Some repos missing is logged, not refused.
func (n *Node) CheckDisk(ctx context.Context) error {
	held, err := n.cfg.Store.HeldReplicas(ctx)
	if err != nil {
		return err
	}
	var missing []transport.RepoID
	for _, r := range held {
		if _, err := n.repoExists(r); errors.Is(err, transport.ErrRepoNotFound) {
			missing = append(missing, r)
		} else if err != nil {
			return err
		}
	}
	switch {
	case len(missing) == 0:
		return nil
	case len(missing) == len(held):
		return fmt.Errorf("%w: PostgreSQL has %d replicas on node %s and none is in %s; "+
			"leave the node down until it is marked dead and its replicas move (F13)", ErrDiskLost, len(held), n.cfg.ID, n.repos)
	default:
		n.cfg.Log.ErrorContext(ctx, "replicas missing from disk; the invariant checker reports them (I1)",
			"missing", len(missing), "held", len(held), "first", int64(missing[0]))
		return nil
	}
}
