package dispatch

import (
	"slices"
	"strings"

	"github.com/firefly-engineering/quartermaster/internal/tracker"
)

// node is an issue as the grouping sees it (ADR 0023): its links to others, by key.
type node struct {
	key      string
	parent   string   // its direct parent epic, "" for none
	blockers []string // its open blockers, in the set or not
	running  bool     // an agent works it alone
}

// refKey names ref for the grouping: GitHub's owner and repo are case-insensitive. A zero ref has
// none.
func refKey(ref tracker.Ref) string {
	if ref == (tracker.Ref{}) {
		return ""
	}
	return strings.ToLower(ref.String())
}

// group is the issues one agent may take, as indices into the grouped nodes.
type group struct {
	members []int // in dependency order, at most the batch cap
	best    int   // the best ranked of the whole group, before the cap
}

// groupNodes splits nodes, the ready issues of one repo in rank order, into the groups to start
// now (one member: alone; more: a batch) and the nodes that wait.
//
// A group is a set joined by a blocker link or a shared direct parent. A node with an open
// blocker outside the set waits, and so does all that depends on it, and any cycle. A running
// node keeps the rest of its group from forming a batch: its members that nothing blocks start
// alone, the others wait. limit caps a group's members, 0 for no cap: the first in dependency
// order go, ties by rank, and the rest are in neither result, for a later batch.
func groupNodes(nodes []node, limit int) (groups []group, waiting []int) {
	// Kahn's order over the whole set, the best ranked first. What is never placed waits.
	placed := map[string]bool{}
	done := make([]bool, len(nodes))
	var order []int
	for {
		i := -1
		for j, n := range nodes {
			if !done[j] && (n.running || !slices.ContainsFunc(n.blockers, func(b string) bool { return !placed[b] })) {
				i = j
				break
			}
		}
		if i < 0 {
			break
		}
		done[i], placed[nodes[i].key] = true, true
		order = append(order, i)
	}
	for i := range nodes {
		if !done[i] {
			waiting = append(waiting, i)
		}
	}

	// The connected components, each in that order.
	var comps [][]int
	for _, i := range order {
		comp := []int{i}
		var rest [][]int
		for _, c := range comps {
			if slices.ContainsFunc(c, func(j int) bool { return linked(nodes[i], nodes[j]) }) {
				comp = append(comp, c...)
			} else {
				rest = append(rest, c)
			}
		}
		comps = append(rest, comp)
	}
	for _, c := range comps {
		if slices.ContainsFunc(c, func(i int) bool { return nodes[i].running }) {
			for _, i := range c {
				switch {
				case nodes[i].running:
				case len(nodes[i].blockers) > 0:
					waiting = append(waiting, i)
				default:
					groups = append(groups, group{members: []int{i}, best: i})
				}
			}
			continue
		}
		slices.SortFunc(c, func(a, b int) int { return slices.Index(order, a) - slices.Index(order, b) })
		g := group{members: c, best: slices.Min(c)}
		if limit > 0 && len(c) > limit {
			g.members = c[:limit]
		}
		groups = append(groups, g)
	}
	slices.Sort(waiting)
	slices.SortFunc(groups, func(a, b group) int { return a.best - b.best })
	return groups, waiting
}

// linked reports whether one of a and b blocks the other, or they share their direct parent.
func linked(a, b node) bool {
	return a.parent != "" && a.parent == b.parent || slices.Contains(a.blockers, b.key) || slices.Contains(b.blockers, a.key)
}
