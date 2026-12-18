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
			if got := refs(choose(tt.cs, tt.s)); !slices.Equal(got, tt.want) {
				t.Errorf("got %v, want %v", got, tt.want)
			}
		})
	}
}

func TestMentions(t *testing.T) {
	t.Parallel()
	g := tracker.Issue{Ref: tracker.Ref{Repo: "acme/web", N: 7}, URL: "https://github.com/acme/web/issues/7"}
	l := tracker.Issue{Ref: tracker.Ref{Workspace: "acme", Team: "ENG", N: 12}, URL: "https://linear.app/acme/issue/ENG-12/title-slug"}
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
	}
	for _, tt := range tests {
		if got := mentions(tt.text, tt.is); got != tt.want {
			t.Errorf("mentions(%q, %s) = %v, want %v", tt.text, tt.is.Ref, got, tt.want)
		}
	}
}

func TestItemID(t *testing.T) {
	t.Parallel()
	for ref, want := range map[tracker.Ref]string{
		{Repo: "acme/web", N: 12}:                "web-12",
		{Repo: "acme/My_Repo.js", N: 3}:          "my-repo-js-3",
		{Repo: "acme/--", N: 3}:                  "issue-3",
		{Workspace: "acme", Team: "ENG", N: 412}: "eng-412",
	} {
		if got := itemID(ref); got != want {
			t.Errorf("itemID(%s) = %q, want %q", ref, got, want)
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
