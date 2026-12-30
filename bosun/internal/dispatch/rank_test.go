package dispatch

import (
	"slices"
	"testing"

	"github.com/firefly-engineering/quartermaster/internal/tracker"
)

func gh(repo string, n int, prio int) tracker.Issue {
	return tracker.Issue{Ref: tracker.Ref{Repo: repo, N: n}, Priority: prio}
}

func lin(team string, n, prio int) tracker.Issue {
	return tracker.Issue{Ref: tracker.Ref{Workspace: "acme", Team: team, N: n}, Priority: prio}
}

// TestRank pins the order: objective, then tracker priority (none last), then project weight,
// then the stable tiebreak.
func TestRank(t *testing.T) {
	t.Parallel()
	cs := []candidate{
		{repo: "o/b", weight: 0, issue: gh("o/b", 1, 0)},                   // 0: no priority, weight 0
		{repo: "o/a", weight: 0, issue: gh("o/a", 9, 0)},                   // 1: same, repo a sorts first
		{repo: "o/a", weight: 0, issue: gh("o/a", 3, 0)},                   // 2: ... and the lower number first
		{repo: "o/w", weight: 5, issue: gh("o/w", 4, 0)},                   // 3: weight 5 beats weight 0
		{repo: "o/l", weight: 0, issue: lin("ENG", 7, 4)},                  // 4: low priority beats none
		{repo: "o/l", weight: 0, issue: lin("ENG", 8, 1)},                  // 5: urgent beats low
		{repo: "o/z", weight: -3, objective: true, issue: gh("o/z", 2, 0)}, // 6: an objective beats everything
		{repo: "o/z", weight: 0, objective: true, issue: lin("ENG", 5, 2)}, // 7: ... objectives rank among themselves
		{repo: "o/a", weight: 0, issue: lin("ENG", 5, 0)},                  // 8: a Linear ref in o/a: its empty Ref.Repo sorts first among o/a's
	}
	rank(cs)
	var got []string
	for _, c := range cs {
		got = append(got, c.issue.Ref.String())
	}
	want := []string{"acme/ENG-5", "o/z#2", "acme/ENG-8", "acme/ENG-7", "o/w#4", "acme/ENG-5", "o/a#3", "o/a#9", "o/b#1"}
	if !slices.Equal(got, want) {
		t.Errorf("order\n got %v\nwant %v", got, want)
	}
}

// TestRankMixed ranks a project's private tasks with its shared issues: beadwork's P0 to P4,
// mapped by its tracker onto Linear's scale, then the weight, then the id.
func TestRankMixed(t *testing.T) {
	t.Parallel()
	bw := func(task string, p int) tracker.Issue {
		return tracker.Issue{Ref: tracker.Ref{Repo: "o/a", Task: task}, Priority: p}
	}
	cs := []candidate{
		{repo: "o/a", issue: gh("o/a", 1, 0)},                   // 0: a GitHub issue has no priority
		{repo: "o/a", issue: bw("bw-bbbb", 0)},                  // 1: a task with no priority ties it; N 0 sorts first, then the id
		{repo: "o/a", issue: bw("bw-aaaa", 0)},                  // 2
		{repo: "o/a", issue: bw("bw-lowp", 4)},                  // 3: P3 and P4 are low
		{repo: "o/a", issue: bw("bw-high", 2)},                  // 4: P1 is high
		{repo: "o/a", issue: bw("bw-urg0", 1)},                  // 5: P0 is urgent
		{repo: "o/a", issue: lin("ENG", 7, 3)},                  // 6: Linear medium
		{repo: "o/a", issue: bw("bw-medi", 3)},                  // 7: P2 is medium: ties Linear's, which sorts first by its empty Ref.Repo
		{repo: "o/w", weight: 9, issue: bw("bw-wght", 0)},       // 8: weight beats the tiebreak, not priority
		{repo: "o/a", objective: true, issue: bw("bw-obj1", 4)}, // 9: an objective beats everything
	}
	rank(cs)
	var got []string
	for _, c := range cs {
		if c.issue.Ref.Beadwork() {
			got = append(got, c.issue.Ref.Task)
		} else {
			got = append(got, c.issue.Ref.String())
		}
	}
	want := []string{"bw-obj1", "bw-urg0", "bw-high", "acme/ENG-7", "bw-medi", "bw-lowp", "bw-wght", "bw-aaaa", "bw-bbbb", "o/a#1"}
	if !slices.Equal(got, want) {
		t.Errorf("order\n got %v\nwant %v", got, want)
	}
}

func TestRankStableOnTies(t *testing.T) {
	t.Parallel()
	a := candidate{repo: "o/a", issue: gh("o/a", 1, 0)}
	b := a
	a.kind, b.kind = implement, triage
	cs := []candidate{b, a}
	rank(cs)
	if cs[0].kind != triage {
		t.Error("equal candidates were reordered")
	}
}

// TestRankDemotedAfterUntried: objectives always rank before non-objectives (even when demoted,
// with untried objectives ahead of demoted ones), while demoted non-objectives rank after all
// untried and first-retry non-objective candidates, still ranking among themselves.
func TestRankDemotedAfterUntried(t *testing.T) {
	t.Parallel()
	cs := []candidate{
		{repo: "o/a", demoted: true, inProfile: true, weight: 10, issue: lin("ENG", 1, 1)},
		{repo: "o/a", demoted: true, weight: 5, issue: gh("o/a", 2, 0)},
		{repo: "o/z", weight: -1, issue: gh("o/z", 9, 0)},
		{repo: "o/b", inProfile: true, issue: gh("o/b", 3, 0)},
		{repo: "o/c", demoted: true, objective: true, issue: gh("o/c", 4, 0)},
		{repo: "o/d", objective: true, issue: gh("o/d", 5, 0)},
	}
	rank(cs)
	var got []string
	for _, c := range cs {
		got = append(got, c.issue.Ref.String())
	}
	want := []string{"o/d#5", "o/c#4", "o/b#3", "o/z#9", "acme/ENG-1", "o/a#2"}
	if !slices.Equal(got, want) {
		t.Errorf("order\n got %v\nwant %v", got, want)
	}
}

func TestChoose(t *testing.T) {
	t.Parallel()
	impl := func(repo string, n int) candidate {
		return candidate{kind: implement, repo: repo, issue: gh(repo, n, 0)}
	}
	tri := func(repo string, n int) candidate {
		return candidate{kind: triage, repo: repo, issue: lin("ENG", n, 0)}
	}
	refs := func(cs []candidate) []string {
		var out []string
		for _, c := range cs {
			out = append(out, c.issue.Ref.String())
		}
		return out
	}
	tests := []struct {
		name string
		cs   []candidate
		s    slots
		want []string
	}{
		{"nothing when the global cap is full", []candidate{impl("o/a", 1)}, slots{0, map[string]int{"o/a": 5}}, nil},
		{"nothing when the project's is", []candidate{impl("o/a", 1)}, slots{5, map[string]int{"o/a": 0}}, nil},
		{"project cap passes over, not ends", []candidate{impl("o/a", 1), impl("o/a", 2), impl("o/b", 3)}, slots{5, map[string]int{"o/a": 1, "o/b": 1}}, []string{"o/a#1", "o/b#3"}},
		{"global cap ends", []candidate{impl("o/a", 1), impl("o/b", 2), impl("o/c", 3)}, slots{2, map[string]int{"o/a": 9, "o/b": 9, "o/c": 9}}, []string{"o/a#1", "o/b#2"}},
		{"a triage takes only a global slot", []candidate{tri("o/a", 1), impl("o/a", 2)}, slots{2, map[string]int{"o/a": 1}}, []string{"acme/ENG-1", "o/a#2"}},
		{"a triage still takes a global slot", []candidate{tri("o/a", 1), impl("o/a", 2)}, slots{1, map[string]int{"o/a": 1}}, []string{"acme/ENG-1"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := refs(slices.DeleteFunc(tt.cs, func(c candidate) bool { return !tt.s.take(c) })); !slices.Equal(got, tt.want) {
				t.Errorf("got %v, want %v", got, tt.want)
			}
		})
	}
}

func TestMentions(t *testing.T) {
	t.Parallel()
	g := tracker.Issue{Ref: tracker.Ref{Repo: "acme/web", N: 7}, URL: "https://github.com/acme/web/issues/7"}
	l := tracker.Issue{Ref: tracker.Ref{Workspace: "acme", Team: "ENG", N: 12}, URL: "https://linear.app/acme/issue/ENG-12/title-slug"}
	bwRef := tracker.Ref{Repo: "acme/web", Task: "bw-a1b2"}
	b := tracker.Issue{Ref: bwRef, URL: bwRef.URL()}
	tests := []struct {
		text string
		is   tracker.Issue
		want bool
	}{
		{"Ship the login page (acme/web#7)", g, true},
		{"fix [acme/web#7](https://github.com/acme/web/issues/7), then more", g, true},
		{"https://github.com/acme/web/issues/7", g, true},
		{"acme/web#70", g, false},
		{"xacme/web#7", g, false},
		{"#7 in acme/web", g, false},
		{"acme/web#8", g, false},
		{"done when acme/ENG-12 is merged", l, true},
		{"ENG-12: checkout", l, true},
		{"(ENG-12)", l, true},
		{"ENG-123", l, false},
		{"MENG-12", l, false},
		{"see https://linear.app/acme/issue/ENG-12", l, true},
		{"ENG-1", l, false},
		{"", l, false},
		{"Ünï ENG-12 ✓", l, true},
		{"finish bw-a1b2.", b, true},
		{"finish bw-a1b2 and more", b, true},
		{"(bw-a1b2)", b, true},
		{"bw-a1b2.1", b, false}, // a child task
		{"bw-a1b22", b, false},
		{"xbw-a1b2", b, false},
		{"bw-0000", b, false},
		{"see beadwork:acme/web/bw-a1b2", b, true},
		{"beadwork:acme/web/bw-a1b2.1", b, false},
	}
	for _, tt := range tests {
		if got := mentions(tt.text, tt.is); got != tt.want {
			t.Errorf("mentions(%q, %s) = %v, want %v", tt.text, tt.is.Ref, got, tt.want)
		}
	}
}

func TestTitle(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]string{
		"Fix the thing":          "Fix the thing",
		"  Fix \n the   thing  ": "Fix the thing",
		"Fix — the thing":        "Fix - the thing", // ` — ` starts an item's summary
		"":                       "o/r#1",
		" \n ":                   "o/r#1",
	} {
		if got := title(in, "o/r#1"); got != want {
			t.Errorf("title(%q) = %q, want %q", in, got, want)
		}
	}
}
