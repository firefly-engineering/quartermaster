package automerge

import (
	"slices"
	"strings"
	"testing"
)

func numbers(s Stack) []int {
	var out []int
	for _, p := range s {
		out = append(out, p.Number)
	}
	return out
}

func TestStacks(t *testing.T) {
	t.Parallel()
	prs := []Open{
		{Number: 3, Head: "c", Base: "b"},
		{Number: 1, Head: "a", Base: "main"},
		{Number: 2, Head: "b", Base: "a"},
		{Number: 9, Head: "solo", Base: "main"},
		{Number: 20, Head: "x", Base: "gone"}, // base leads nowhere
		{Number: 30, Head: "p", Base: "main"},
		{Number: 31, Head: "q1", Base: "p"},
		{Number: 32, Head: "q2", Base: "p"}, // forks
		{Number: 40, Head: "m", Base: "main", Fork: true},
		{Number: 41, Head: "n", Base: "m"}, // sits on a fork's head: left out, the fork PR (held by its gate) ends its chain
	}
	stacks, skipped := Stacks(prs, "main")
	var got [][]int
	for _, s := range stacks {
		got = append(got, numbers(s))
	}
	want := [][]int{{1, 2, 3}, {9}, {40}}
	if len(got) != len(want) {
		t.Fatalf("stacks = %v, want %v", got, want)
	}
	for i := range want {
		if !slices.Equal(got[i], want[i]) {
			t.Errorf("stack %d = %v, want %v", i, got[i], want[i])
		}
	}
	if len(skipped) != 1 || !strings.Contains(skipped[0], "#30 forks above #30") {
		t.Errorf("skipped = %q", skipped)
	}
	if stacks[0].Top().Number != 3 {
		t.Errorf("top = %d", stacks[0].Top().Number)
	}
}
