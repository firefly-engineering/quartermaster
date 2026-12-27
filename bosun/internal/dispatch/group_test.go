package dispatch

import (
	"fmt"
	"slices"
	"strings"
	"testing"
)

func TestGroupNodes(t *testing.T) {
	t.Parallel()
	n := func(key, parent string, blockers ...string) node {
		return node{key: key, parent: parent, blockers: blockers}
	}
	running := func(n node) node { n.running = true; return n }
	tests := []struct {
		name  string
		nodes []node // in rank order
		limit int
		want  string // the groups, their members in order, then what waits
	}{
		{"nothing", nil, 0, "wait:"},
		{"unrelated", []node{n("1", ""), n("2", "")}, 0, "[1] [2] wait:"},
		{"chain, ranked backwards", []node{n("3", "", "2"), n("2", "", "1"), n("1", "")}, 0, "[1 2 3] wait:"},
		{"diamond", []node{n("1", ""), n("4", "", "2", "3"), n("3", "", "1"), n("2", "", "1")}, 0, "[1 3 2 4] wait:"},
		{"two roots joined late", []node{n("1", ""), n("2", ""), n("3", "", "1", "2")}, 0, "[1 2 3] wait:"},
		{"epic siblings with no links", []node{n("1", "e"), n("2", "f"), n("3", "e")}, 0, "[1 3] [2] wait:"},
		{"sub-epic split", []node{n("1", "e"), n("2", "e"), n("3", "sub"), n("4", "sub")}, 0, "[1 2] [3 4] wait:"},
		{"blocker joins sub-epics", []node{n("1", "e"), n("2", "e"), n("3", "sub", "2"), n("4", "sub")}, 0, "[1 2 3 4] wait:"},
		{"outside blocker, and its dependents", []node{n("1", "e"), n("2", "e", "out"), n("3", "e", "2"), n("4", "e")}, 0, "[1 4] wait: 2 3"},
		{"outside blocker leaves one", []node{n("1", "e"), n("2", "e", "out")}, 0, "[1] wait: 2"},
		{"cut", []node{n("3", "", "2"), n("2", "", "1"), n("1", "")}, 2, "[1 2] wait:"},
		{"cut at its size", []node{n("1", "e"), n("2", "e")}, 2, "[1 2] wait:"},
		{"running member", []node{n("1", "e"), running(n("2", "e")), n("3", "e", "2"), n("4", "", "3")}, 0, "[1] wait: 3 4"},
		{"running elsewhere", []node{running(n("1", "e")), n("2", "f"), n("3", "f")}, 0, "[2 3] wait:"},
		{"cycle", []node{n("1", "", "2"), n("2", "", "1"), n("3", "", "1"), n("4", "")}, 0, "[4] wait: 1 2 3"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			keys := func(is []int) string {
				var out []string
				for _, i := range is {
					out = append(out, tt.nodes[i].key)
				}
				return strings.Join(out, " ")
			}
			groups, waiting := groupNodes(tt.nodes, tt.limit)
			var got []string
			for _, g := range groups {
				got = append(got, fmt.Sprintf("[%s]", keys(g.members)))
			}
			var waitNodes []int
			for _, w := range waiting {
				waitNodes = append(waitNodes, w.node)
			}
			got = append(got, strings.TrimSpace("wait: "+keys(waitNodes)))
			if s := strings.Join(got, " "); s != tt.want {
				t.Errorf("got  %s\nwant %s", s, tt.want)
			}
		})
	}
}

// A group's rank is its best member's, even one the cap leaves for a later batch.
func TestGroupBestBeforeCut(t *testing.T) {
	t.Parallel()
	nodes := []node{{key: "3", blockers: []string{"2"}}, {key: "9"}, {key: "2", blockers: []string{"1"}}, {key: "1"}}
	groups, _ := groupNodes(nodes, 2)
	if len(groups) != 2 || groups[0].best != 0 || !slices.Equal(groups[0].members, []int{3, 2}) {
		t.Errorf("groups %+v", groups)
	}
}

func TestGroupNodesSolo(t *testing.T) {
	t.Parallel()
	n := func(key, parent string, blockers ...string) node {
		return node{key: key, parent: parent, blockers: blockers}
	}
	solo := func(x node) node { x.solo = true; return x }
	running := func(x node) node { x.running = true; return x }
	tests := []struct {
		name  string
		nodes []node
		limit int
		want  string
	}{
		{"all solo chain", []node{solo(n("1", "")), solo(n("2", "", "1")), solo(n("3", "", "2"))}, 0, "[1] wait: 2(1) 3(2)"},
		{"all solo siblings", []node{solo(n("1", "e")), solo(n("2", "e")), solo(n("3", "e"))}, 0, "[1] [2] [3] wait:"},
		{"two siblings, one solo", []node{solo(n("1", "e")), n("2", "e")}, 0, "[1] [2] wait:"},
		{"solo ranked before batch", []node{solo(n("1", "e")), n("2", "e"), n("3", "e")}, 0, "[1] [2 3] wait:"},
		{"solo ranked after batch", []node{n("1", "e"), solo(n("2", "e")), n("3", "e")}, 0, "[1 3] [2] wait:"},
		{"solo in middle of chain", []node{n("1", ""), n("2", "", "1"), solo(n("3", "", "2")), n("4", "", "3")}, 0, "[1 2] wait: 3(2) 4(3)"},
		{"solo in middle of epic chain", []node{n("1", "e"), solo(n("2", "e", "1")), n("3", "e", "2"), n("4", "e")}, 0, "[1 4] wait: 2(1) 3(2)"},
		{"solo at head of chain", []node{solo(n("1", "")), n("2", "", "1"), n("3", "", "2")}, 0, "[1] wait: 2(1) 3(2)"},
		{"solo does not bridge epics", []node{n("1", "e"), n("2", "f"), solo(n("3", "e", "2")), n("4", "f")}, 0, "[1] [2 4] wait: 3(2)"},
		{"solo blocked outside", []node{solo(n("1", "", "out"))}, 0, "wait: 1(out)"},
		{"running solo sibling leaves rest to batch", []node{running(solo(n("1", "e"))), n("2", "e"), n("3", "e"), n("4", "", "1")}, 0, "[2 3] wait: 4(1)"},
		{"diamond with solo branch", []node{n("1", ""), solo(n("2", "", "1")), n("3", "", "1"), n("4", "", "3", "2")}, 0, "[1 3] wait: 2(1) 4(2)"},
		{"diamond with independent solo blocker", []node{n("1", ""), n("2", "", "1"), solo(n("3", "")), n("4", "", "2", "3")}, 0, "[1 2] [3] wait: 4(3)"},
		{"solo cycle", []node{solo(n("1", "", "2")), solo(n("2", "", "1"))}, 0, "wait: 1(2) 2(1)"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			keys := func(is []int) string {
				var out []string
				for _, i := range is {
					out = append(out, tt.nodes[i].key)
				}
				return strings.Join(out, " ")
			}
			groups, waiting := groupNodes(tt.nodes, tt.limit)
			var got []string
			for _, g := range groups {
				got = append(got, fmt.Sprintf("[%s]", keys(g.members)))
			}
			var ws []string
			for _, w := range waiting {
				ws = append(ws, fmt.Sprintf("%s(%s)", tt.nodes[w.node].key, w.blocker))
			}
			got = append(got, strings.TrimSpace("wait: "+strings.Join(ws, " ")))
			if s := strings.Join(got, " "); s != tt.want {
				t.Errorf("got  %s\nwant %s", s, tt.want)
			}
		})
	}
}
