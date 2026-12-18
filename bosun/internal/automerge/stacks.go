package automerge

import "fmt"

// Open is an open PR as the pull list reports it.
type Open struct {
	Number     int
	URL        string
	Head, Base string
	HeadSHA    string
	Fork       bool
	Draft      bool
	Labels     []string
}

// Stack is PRs in merge order, bottom first: the bottom's base is the default branch, and
// each other PR's base is the head of the one below.
type Stack []Open

// Top is the stack's last PR.
func (s Stack) Top() Open { return s[len(s)-1] }

// Stacks chains the open PRs whose bases lead to the default branch def. A PR on def is a
// stack of one. A PR whose base chain does not end on def is left out, and so is a chain that
// forks, two PRs on one base, which is no stack: it is returned in skipped, as a message.
// Fork PRs never parent another, since a branch of the same name elsewhere is not their head.
func Stacks(prs []Open, def string) (stacks []Stack, skipped []string) {
	children := map[string][]Open{}
	for _, pr := range prs {
		children[pr.Base] = append(children[pr.Base], pr)
	}
	for _, root := range children[def] {
		var s Stack
		forked := 0
		for cur, seen := root, map[int]bool{}; ; {
			if seen[cur.Number] {
				break
			}
			seen[cur.Number] = true
			s = append(s, cur)
			if cur.Fork {
				break
			}
			next := children[cur.Head]
			if len(next) > 1 {
				forked = cur.Number
				break
			}
			if len(next) == 0 {
				break
			}
			cur = next[0]
		}
		if forked != 0 {
			skipped = append(skipped, fmt.Sprintf("the stack from #%d forks above #%d: not a stack", root.Number, forked))
			continue
		}
		stacks = append(stacks, s)
	}
	return stacks, skipped
}
