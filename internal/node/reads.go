package node

import (
	"context"
	"fmt"

	"github.com/hyperspike/gitdb/internal/transport"
)

// Pin implements gitapi.Repos for the public API's reads (M5.R4): under the repo lock, so no
// Apply runs meanwhile, read this replica's applied generation, check it against atLeast, and run
// fn, which resolves the request's revisions. The refs fn reads are then exactly PostgreSQL's
// at that generation (I2). The lock is held only while revisions resolve; the read's real
// work runs on object ids after it is released.
func (n *Node) Pin(ctx context.Context, repo transport.RepoID, atLeast transport.Generation, fn func(dir string, gen transport.Generation) error) error {
	if err := n.inject(ctx, true); err != nil {
		return err
	}
	if err := n.recoverOnce(ctx, repo); err != nil {
		return err
	}
	dir, err := n.repoExists(repo)
	if err != nil {
		return err
	}
	unlock := n.locks.lock(repo)
	defer unlock()
	applied, err := n.cfg.Store.Applied(ctx, repo)
	if err != nil {
		return err
	}
	if applied < atLeast {
		return fmt.Errorf("%w: repo %d is at generation %d, below %d", transport.ErrConflict, repo, applied, atLeast)
	}
	return fn(dir, applied)
}
