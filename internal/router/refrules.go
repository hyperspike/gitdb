package router

import (
	"slices"

	"github.com/hyperspike/gitdb/internal/auth"
)

// Ref-rule refusals, shown on the client's ng line.
const (
	msgRefScope     = "gitdb: this credential may not push to this ref"
	msgRefMinRole   = "gitdb: protected ref, pushing needs admin"
	msgRefNoDelete  = "gitdb: protected ref, deletion prohibited"
	msgRefNoForce   = "gitdb: protected ref, non-fast-forward update prohibited"
	reasonNonFF     = "non_fast_forward"
	reasonPolicyAll = "hook"
)

// admitRefs applies the checks that need only the commands (design §11.3, at admission): the
// credential's ref patterns, each matching rule's min_role, and block_delete. It sets Result
// on each refused command and returns the commands still live, plus the refs whose updates
// the hook runner must check for fast-forward (block_force). An admin passes a rule with
// admin_bypass; nobody passes a credential's own ref patterns.
func admitRefs(rules []RefRule, role auth.Role, p *auth.Principal, cmds []*command) (live []*command, blockForce []string) {
	for _, c := range cmds {
		if p != nil && len(p.Scope.RefPatterns) > 0 && !auth.MatchAnyRef(p.Scope.RefPatterns, c.Name) {
			c.refuse(reasonForbidden, msgRefScope)
			continue
		}
		force := false
		for _, r := range rules {
			if !auth.MatchRef(r.Pattern, c.Name) {
				continue
			}
			if role < r.MinRole {
				c.refuse(reasonRefRule, msgRefMinRole)
				break
			}
			bypass := role >= auth.Admin && r.AdminBypass
			if c.isDelete() && r.BlockDelete && !bypass {
				c.refuse(reasonRefRule, msgRefNoDelete)
				break
			}
			if r.BlockForce && !bypass && !c.isCreate() && !c.isDelete() {
				force = true
			}
		}
		if c.Result == "" && force {
			blockForce = append(blockForce, c.Name)
		}
	}
	live = slices.DeleteFunc(slices.Clone(cmds), func(c *command) bool { return c.Result != "" })
	return live, blockForce
}
