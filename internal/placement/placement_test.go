package placement

import (
	"slices"
	"testing"
)

func ids(ns []Node) []string {
	out := make([]string, len(ns))
	for i, n := range ns {
		out[i] = n.ID
	}
	return out
}

func TestPick(t *testing.T) {
	for _, tc := range []struct {
		name  string
		cands []Node
		held  []Node
		n     int
		want  []string
	}{
		{
			name:  "no domains: most free space, as before",
			cands: []Node{{ID: "a", Free: 1}, {ID: "b", Free: 3}, {ID: "c", Free: 2}, {ID: "d", Free: 3}},
			n:     3, want: []string{"b", "d", "c"},
		},
		{
			// The K1 rehearsal's shape: four nodes on two hosts.
			name: "hosts before free space",
			cands: []Node{
				{ID: "n1", Host: "h1", Free: 9}, {ID: "n2", Host: "h1", Free: 8},
				{ID: "n3", Host: "h2", Free: 1}, {ID: "n4", Host: "h2", Free: 2},
			},
			n: 3, want: []string{"n1", "n4", "n2"},
		},
		{
			name: "zones before hosts",
			cands: []Node{
				{ID: "a1", Zone: "a", Host: "h1", Free: 9}, {ID: "a2", Zone: "a", Host: "h2", Free: 9},
				{ID: "b1", Zone: "b", Host: "h1", Free: 1}, {ID: "c1", Zone: "c", Host: "h1", Free: 1},
			},
			n: 3, want: []string{"a1", "b1", "c1"},
		},
		{
			name:  "fewest replicas in the zone when every zone is used",
			cands: []Node{{ID: "a2", Zone: "a", Free: 9}, {ID: "b2", Zone: "b", Free: 1}},
			held:  []Node{{ID: "a1", Zone: "a"}, {ID: "a3", Zone: "a"}, {ID: "b1", Zone: "b"}},
			n:     1, want: []string{"b2"},
		},
		{
			name:  "a replacement avoids the survivors' host",
			cands: []Node{{ID: "n2", Host: "h1", Free: 9}, {ID: "n5", Host: "h3", Free: 1}},
			held:  []Node{{ID: "n1", Host: "h1"}, {ID: "n3", Host: "h2"}},
			n:     1, want: []string{"n5"},
		},
		{
			name:  "host names are per zone",
			cands: []Node{{ID: "x", Zone: "b", Host: "h1", Free: 1}, {ID: "y", Zone: "a", Host: "h2", Free: 9}},
			held:  []Node{{ID: "w", Zone: "a", Host: "h1"}},
			n:     1, want: []string{"x"},
		},
		{
			name:  "fewer candidates than wanted",
			cands: []Node{{ID: "a"}},
			n:     3, want: []string{"a"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := ids(Pick(tc.cands, tc.held, tc.n)); !slices.Equal(got, tc.want) {
				t.Errorf("Pick = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestWorstAndBetter(t *testing.T) {
	// Two replicas share h1; a node on a third host appears.
	held := []Node{{ID: "n1", Host: "h1", Free: 5}, {ID: "n2", Host: "h1", Free: 3}, {ID: "n3", Host: "h2"}}
	fresh := Node{ID: "n5", Host: "h3"}
	if !Better(held, fresh) {
		t.Error("moving to a third host isn't Better")
	}
	set := append(slices.Clone(held), fresh)
	if w := Worst(set, "n5"); set[w].ID != "n2" {
		t.Errorf("Worst = %s, want n2 (on the shared host, with less free space)", set[w].ID)
	}
	if Better(held, Node{ID: "n4", Host: "h2"}) {
		t.Error("moving to a host already used is Better")
	}
	if Better([]Node{{ID: "a"}, {ID: "b"}, {ID: "c"}}, Node{ID: "d"}) {
		t.Error("a move between hosts that are all distinct is Better")
	}
	// Two zones, three replicas: one zone must hold two, and nothing improves that.
	twoZones := []Node{{ID: "a1", Zone: "a"}, {ID: "a2", Zone: "a"}, {ID: "b1", Zone: "b"}}
	if Better(twoZones, Node{ID: "b2", Zone: "b"}) {
		t.Error("a move within two zones is Better")
	}
	if !Better(twoZones, Node{ID: "c1", Zone: "c"}) {
		t.Error("moving to a third zone isn't Better")
	}
	if w := Worst([]Node{{ID: "only"}}, "only"); w != -1 {
		t.Errorf("Worst with only the kept node = %d, want -1", w)
	}
}

func TestSpread(t *testing.T) {
	s := SpreadOf([]Node{{ID: "a", Zone: "z", Host: "h"}, {ID: "b", Zone: "z", Host: "h"}, {ID: "c", Zone: "y"}})
	if s != (Spread{Zones: 2, Hosts: 2}) {
		t.Errorf("SpreadOf = %+v", s)
	}
	if !SharesHost([]Node{{ID: "a", Host: "h"}, {ID: "b", Host: "h"}}) || SharesHost([]Node{{ID: "a"}, {ID: "b"}}) {
		t.Error("SharesHost wrong; unknown hosts must count as distinct")
	}
}

func TestSwap(t *testing.T) {
	held := []Node{{ID: "n1", Zone: "a", Host: "h1"}, {ID: "n2", Zone: "a", Host: "h2"}, {ID: "n3", Zone: "b", Host: "h3"}}
	for _, tc := range []struct {
		name string
		from string
		to   Node
		want bool
	}{
		{"same zone, new host", "n1", Node{ID: "n4", Zone: "a", Host: "h4"}, true},
		{"onto a host it already holds", "n1", Node{ID: "n4", Zone: "a", Host: "h2"}, false},
		{"loses zone b", "n3", Node{ID: "n4", Zone: "a", Host: "h4"}, false},
		{"zone b for zone b", "n3", Node{ID: "n4", Zone: "b", Host: "h4"}, true},
		{"widens: a third zone", "n1", Node{ID: "n4", Zone: "c", Host: "h4"}, true},
		{"not held", "n9", Node{ID: "n4", Zone: "a", Host: "h4"}, false},
		{"unknown hosts count apart", "n1", Node{ID: "n4", Zone: "a"}, true},
	} {
		if got := Swap(held, tc.from, tc.to); got != tc.want {
			t.Errorf("%s: Swap = %v, want %v", tc.name, got, tc.want)
		}
	}
}
