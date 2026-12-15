// Package placement chooses where a repo's replicas live (design §7, "Placement"): spread over
// zones first, then over hosts, then onto the node with the most free space.
//
// Write quorum makes this matter. A push is acknowledged once Q replicas have it, so it
// survives the loss of whatever doesn't hold all Q of them at once. Replicas on one host share
// that host's fate, and replicas in one zone share the zone's.
//
// Spreading is a preference, never a refusal: a cluster with two hosts still places three
// replicas, two of them on one host. The reconciler moves a replica later when a better place
// appears (Better, Worst), and gitdb_repos_misplaced counts what it can't fix. It moves one
// off a full node only where the spread stays as wide (Swap).
package placement

import (
	"cmp"
	"slices"
)

// Node is a node as placement sees it.
type Node struct {
	ID string
	// Zone is free text; nodes with none share the zone "".
	Zone string
	// Host is the machine, unique within its zone; "" is unknown, which counts as a host of its
	// own, as every node did before failure domains existed.
	Host string
	// Free is the node's free space in bytes.
	Free int64
}

// host is the node's host, qualified by its zone so equal names in two zones differ.
func (n Node) host() string {
	if n.Host == "" {
		return n.Zone + "\x00\x00" + n.ID
	}
	return n.Zone + "\x00" + n.Host
}

// Spread is how widely a set of replicas is spread: its distinct zones, then distinct hosts.
type Spread struct{ Zones, Hosts int }

// Less reports whether s is narrower than o.
func (s Spread) Less(o Spread) bool {
	if s.Zones != o.Zones {
		return s.Zones < o.Zones
	}
	return s.Hosts < o.Hosts
}

// SpreadOf measures a set of replicas.
func SpreadOf(nodes []Node) Spread {
	zones, hosts := map[string]bool{}, map[string]bool{}
	for _, n := range nodes {
		zones[n.Zone], hosts[n.host()] = true, true
	}
	return Spread{Zones: len(zones), Hosts: len(hosts)}
}

// SharesHost reports whether two of the nodes are on one host.
func SharesHost(nodes []Node) bool { return SpreadOf(nodes).Hosts < len(nodes) }

// counts tallies replicas per zone and per host.
type counts struct{ zone, host map[string]int }

func tally(nodes []Node) counts {
	c := counts{zone: map[string]int{}, host: map[string]int{}}
	for _, n := range nodes {
		c.add(n)
	}
	return c
}

func (c counts) add(n Node) { c.zone[n.Zone]++; c.host[n.host()]++ }

// Pick chooses up to n of cands, one at a time, each the best given held and those chosen
// before it: the zone holding fewest of them, then the host holding fewest, then the most free
// space, then the lowest id. cands must not include a node in held. It returns fewer than n
// only when cands run out.
func Pick(cands, held []Node, n int) []Node {
	c := tally(held)
	left := append([]Node(nil), cands...)
	var out []Node
	for len(out) < n && len(left) > 0 {
		best := 0
		for i := 1; i < len(left); i++ {
			if better(left[i], left[best], c) {
				best = i
			}
		}
		out = append(out, left[best])
		c.add(left[best])
		left = append(left[:best], left[best+1:]...)
	}
	return out
}

func better(a, b Node, c counts) bool {
	if d := cmp.Compare(c.zone[a.Zone], c.zone[b.Zone]); d != 0 {
		return d < 0
	}
	if d := cmp.Compare(c.host[a.host()], c.host[b.host()]); d != 0 {
		return d < 0
	}
	if a.Free != b.Free {
		return a.Free > b.Free
	}
	return a.ID < b.ID
}

// Worst returns the index in set of the replica to give up: the one whose removal leaves the
// widest spread, then the one in the most crowded zone and host, then the one with the least
// free space, then the highest id. The replica with id keep is never chosen; Worst returns -1
// when nothing else is in set.
func Worst(set []Node, keep string) int {
	c := tally(set)
	worst := -1
	var (
		worstNode  Node
		worstAfter Spread
	)
	for i, n := range set {
		if n.ID == keep {
			continue
		}
		after := SpreadOf(without(set, i))
		if worst < 0 || worstAfter.Less(after) || (after == worstAfter && crowded(n, worstNode, c)) {
			worst, worstNode, worstAfter = i, n, after
		}
	}
	return worst
}

// crowded reports whether a is a better replica to give up than b, the two leaving equal spreads.
func crowded(a, b Node, c counts) bool {
	if d := cmp.Compare(c.zone[a.Zone], c.zone[b.Zone]); d != 0 {
		return d > 0
	}
	if d := cmp.Compare(c.host[a.host()], c.host[b.host()]); d != 0 {
		return d > 0
	}
	if a.Free != b.Free {
		return a.Free < b.Free
	}
	return a.ID > b.ID
}

func without(set []Node, i int) []Node {
	out := make([]Node, 0, len(set)-1)
	out = append(out, set[:i]...)
	return append(out, set[i+1:]...)
}

// Better reports whether adding c to held and then giving up held's Worst replica spreads the
// repo more widely than held already is. It is what makes a move worth a seed.
func Better(held []Node, c Node) bool {
	set := append(append([]Node(nil), held...), c)
	w := Worst(set, c.ID)
	if w < 0 {
		return false
	}
	return SpreadOf(held).Less(SpreadOf(without(set, w)))
}

// Swap reports whether replacing the replica on node from with one on to leaves held spread at
// least as widely as it is. A move for space is made only then: free space never buys a
// narrower spread.
func Swap(held []Node, from string, to Node) bool {
	i := slices.IndexFunc(held, func(n Node) bool { return n.ID == from })
	if i < 0 {
		return false
	}
	return !SpreadOf(append(without(held, i), to)).Less(SpreadOf(held))
}
