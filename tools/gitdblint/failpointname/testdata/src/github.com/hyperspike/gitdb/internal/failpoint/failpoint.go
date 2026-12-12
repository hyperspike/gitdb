package failpoint

import "context"

const NodeHeartbeat = "node/heartbeat"

func Inject(context.Context, string) error { return nil }
