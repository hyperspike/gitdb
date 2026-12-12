package linearizability

import (
	"fmt"
	"hash/fnv"
	"maps"
	"slices"
	"strings"

	"github.com/anishathalye/porcupine"
)

// Refs is a repo's refs, name to object id; an absent name is an absent ref.
type Refs map[string]string

// Outcome is what a push's client saw.
type Outcome int

const (
	// Applied means git push exited 0. Every command took effect.
	Applied Outcome = iota
	// Rejected means a lease (old value) didn't hold, so nothing took effect.
	Rejected
	// Failed means the push failed before the commit point (e.g. no quorum), so nothing took effect
	// and nothing is known about the refs.
	Failed
	// Unknown means the push may or may not have taken effect (F7).
	Unknown
)

func (o Outcome) String() string {
	return [...]string{"applied", "rejected", "failed", "unknown"}[o]
}

// Input is one operation on one repo: a push of Commands, or a read when Commands is empty.
type Input struct {
	Repo     string
	Commands []Command
}

// Command is one ref update: Old is the lease ("" = must be absent), New the value ("" =
// delete).
type Command struct {
	Ref, Old, New string
}

// Output is an operation's result: Outcome for a push, Refs for a read.
type Output struct {
	Outcome Outcome
	Refs    Refs
}

func leasesHold(s Refs, cmds []Command) bool {
	for _, c := range cmds {
		if s[c.Ref] != c.Old {
			return false
		}
	}
	return true
}

func apply(s Refs, cmds []Command) Refs {
	n := maps.Clone(s)
	if n == nil {
		n = Refs{}
	}
	for _, c := range cmds {
		if c.New == "" {
			delete(n, c.Ref)
		} else {
			n[c.Ref] = c.New
		}
	}
	return n
}

func equalRefs(a, b Refs) bool { return maps.Equal(a, b) }

// Model is the per-repo register-with-CAS model of plan §4.5. Each repo is a partition whose
// state is its whole ref map; a push is a CAS over the refs it names (all of them for --atomic),
// and a read must see exactly the current map.
var Model = porcupine.NondeterministicModel{
	Partition: func(history []porcupine.Operation) [][]porcupine.Operation {
		by := map[string][]porcupine.Operation{}
		for _, op := range history {
			r := op.Input.(Input).Repo
			by[r] = append(by[r], op)
		}
		out := make([][]porcupine.Operation, 0, len(by))
		for _, k := range slices.Sorted(maps.Keys(by)) {
			out = append(out, by[k])
		}
		return out
	},
	Init: func() []interface{} { return []interface{}{Refs{}} },
	Step: func(state, input, output interface{}) []interface{} {
		s, in, out := state.(Refs), input.(Input), output.(Output)
		if len(in.Commands) == 0 { // read
			if equalRefs(s, out.Refs) {
				return []interface{}{s}
			}
			return nil
		}
		switch out.Outcome {
		case Applied:
			if leasesHold(s, in.Commands) {
				return []interface{}{apply(s, in.Commands)}
			}
			return nil
		case Rejected:
			if !leasesHold(s, in.Commands) {
				return []interface{}{s}
			}
			return nil
		case Failed:
			return []interface{}{s}
		default: // Unknown: either it applied (if it could) or it didn't
			if leasesHold(s, in.Commands) {
				return []interface{}{s, apply(s, in.Commands)}
			}
			return []interface{}{s}
		}
	},
	Equal: func(a, b interface{}) bool { return equalRefs(a.(Refs), b.(Refs)) },
	Hash: func(state interface{}) uint64 {
		h := fnv.New64a()
		s := state.(Refs)
		for _, k := range slices.Sorted(maps.Keys(s)) {
			_, _ = h.Write([]byte(k + "=" + s[k] + ";"))
		}
		return h.Sum64()
	},
	DescribeOperation: func(input, output interface{}) string {
		in, out := input.(Input), output.(Output)
		if len(in.Commands) == 0 {
			return fmt.Sprintf("read %s -> %s", in.Repo, describe(out.Refs))
		}
		var parts []string
		for _, c := range in.Commands {
			parts = append(parts, fmt.Sprintf("%s %s->%s", strings.TrimPrefix(c.Ref, "refs/heads/"), abbrev(c.Old), abbrev(c.New)))
		}
		return fmt.Sprintf("push %s [%s] %s", in.Repo, strings.Join(parts, " "), out.Outcome)
	},
	DescribeState: func(state interface{}) string { return describe(state.(Refs)) },
}

func describe(r Refs) string {
	var parts []string
	for _, k := range slices.Sorted(maps.Keys(r)) {
		parts = append(parts, strings.TrimPrefix(k, "refs/heads/")+"="+abbrev(r[k]))
	}
	return "{" + strings.Join(parts, " ") + "}"
}

func abbrev(h string) string {
	if h == "" {
		return "∅"
	}
	return h[:min(7, len(h))]
}
