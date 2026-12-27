package router

import (
	"context"
	"strings"
)

// msgMaintenance starts every refusal while gitdb is read-only; the reason follows.
const msgMaintenance = "gitdb: read-only for maintenance: "

func maintenanceMsg(reason string) string { return msgMaintenance + reason }

// readOnly returns the reason and true while gitdb is read-only, from Config.ReadOnly. It's
// the early refusal, before a write sends objects to the nodes; the CAS checks the row itself.
func (r *Router) readOnly(ctx context.Context) (string, bool) {
	if r.cfg.ReadOnly == nil {
		return "", false
	}
	return r.cfg.ReadOnly(ctx)
}

func isMaintenance(msg string) bool { return strings.HasPrefix(msg, msgMaintenance) }
