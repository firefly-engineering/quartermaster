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
	solo     bool     // opted out of batches (by label or project config)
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

// wait is a node that cannot start yet, as an index into the grouped nodes, and the key of the
// blocker that held it.
type wait struct {
	node    int
	blocker string
}

// groupNodes splits nodes, the ready issues of one repo in rank order, into the groups to start
// now (one member: alone; more: a batch) and the nodes that wait, each with the blocker key that
// held it.
//
// A group is a set joined by a blocker link or a shared direct parent. A solo node joins no
// group: with no open blocker it starts alone, with one it waits, and anything depending on it
// waits until it closes. A node with an open blocker outside the set waits, and so does all that
// depends on it, and any cycle. A running node keeps the rest of its group from forming a batch:
// its members that nothing blocks start alone, the others wait. limit caps a group's members, 0
// for no cap: the first in dependency order go, ties by rank, and the rest are in neither result,
// for a later batch.
func groupNodes(nodes []node, limit int) (groups []group, waiting []wait) {
	// alone starts node i by itself, or makes it wait on an open blocker; used for solo nodes and
	// for the group of a running one.
	alone := func(i int) {
		switch {
		case nodes[i].running:
		case len(nodes[i].blockers) > 0:
			waiting = append(waiting, wait{node: i, blocker: nodes[i].blockers[0]})
		default:
			groups = append(groups, group{members: []int{i}, best: i})
		}
	}
	placed := map[string]bool{}
	done := make([]bool, len(nodes))
	for i, n := range nodes {
		if !n.solo {
			continue
		}
		done[i] = true
		alone(i)
	}
	// Kahn's order over the non-solo set, the best ranked first. Solo nodes never enter placed or
	// comps, so their dependents stay undone and wait below.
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
	for i, n := range nodes {
		if done[i] {
			continue
		}
		j := slices.IndexFunc(n.blockers, func(b string) bool { return !placed[b] })
		waiting = append(waiting, wait{node: i, blocker: n.blockers[j]})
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
				alone(i)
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
	slices.SortFunc(waiting, func(a, b wait) int { return a.node - b.node })
	slices.SortFunc(groups, func(a, b group) int { return a.best - b.best })
	return groups, waiting
}

// linked reports whether one of a and b blocks the other, or they share their direct parent.
func linked(a, b node) bool {
	return a.parent != "" && a.parent == b.parent || slices.Contains(a.blockers, b.key) || slices.Contains(b.blockers, a.key)
}
