package a

import (
	"context"

	"github.com/hyperspike/gitdb/internal/failpoint"
)

const local = "node/heartbeat"

func f(ctx context.Context, dyn string) {
	_ = failpoint.Inject(ctx, failpoint.NodeHeartbeat)
	_ = failpoint.Inject(ctx, "node/heartbeat") // want `failpoint name must be a constant`
	_ = failpoint.Inject(ctx, local)            // want `failpoint name must be a constant`
	_ = failpoint.Inject(ctx, dyn)              // want `failpoint name must be a constant`
}
