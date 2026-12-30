package dispatch

import (
	"bytes"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/firefly-engineering/quartermaster/bosun/internal/automerge"
	"github.com/firefly-engineering/quartermaster/bosun/internal/readystate"
	"github.com/firefly-engineering/quartermaster/bosun/internal/worklog"
	"github.com/firefly-engineering/quartermaster/internal/tracker"
	"github.com/firefly-engineering/quartermaster/internal/tracker/trackertest"
	"github.com/firefly-engineering/quartermaster/internal/vocab"
)

var work = worklog.Profile{Name: "work", Projects: []string{"acme/*"}}

func objective(text string) worklog.Day {
	return worklog.Day{Objectives: []worklog.Objective{{Text: text, State: "IN_PROGRESS"}}}
}

// With one free slot, the profile decides over the priority and the weight, and an objective over
// the profile; a slot that nothing in the profile wants goes to what is outside it.
func TestProfileRanksItsProjectsFirst(t *testing.T) {
	t.Parallel()
	inside, outside := ready("acme/web", 1), ready("me/tool", 2)
	outside.Priority = 1
	for _, tt := range []struct {
		name    string
		profile worklog.Profile
		issues  []tracker.Issue
		day     worklog.Day
		want    string
	}{
		{"none ranks by priority", worklog.Profile{}, []tracker.Issue{inside, outside}, worklog.Day{}, "dispatch tool-2 fresh"},
		{"in the profile first", work, []tracker.Issue{inside, outside}, worklog.Day{}, "dispatch web-1 fresh"},
		{"nothing ready in it", work, []tracker.Issue{outside}, worklog.Day{}, "dispatch tool-2 fresh"},
		{"an objective outside it", work, []tracker.Issue{inside, outside}, objective("me/tool#2"), "dispatch tool-2 fresh"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := trackertest.New(t)
			for _, is := range tt.issues {
				f.Add(is)
			}
			cfg := ghCfg(1, "acme/web", "me/tool")
			cfg.Projects["me/tool"].Dispatch.Weight = 9
			n := &notes{day: tt.day}
			if err := (Pass{Notes: n, GitHub: f, Profile: tt.profile}).Run(t.Context(), cfg); err != nil {
				t.Fatal(err)
			}
			if got := dispatched(n); !slices.Equal(got, []string{tt.want}) {
				t.Errorf("dispatched %q, want %q", got, tt.want)
			}
		})
	}
}

// A triage outside the profile waits for the picks inside it, and goes before those outside, as a triage
// does with no profile.
func TestProfileTriageOutsideWaitsForPicksInside(t *testing.T) {
	t.Parallel()
	outsider := newIssue(1, "ann")
	outsider.Ref = tracker.Ref{Repo: "me/c", N: 3}
	inside, outside := ready("acme/a", 1), ready("me/c", 2)
	for _, tt := range []struct {
		name    string
		profile worklog.Profile
		max     int
		issues  []tracker.Issue
		want    []string
	}{
		{"one slot goes inside", work, 1, []tracker.Issue{inside, outsider, outside}, []string{"dispatch a-1 fresh"}},
		{"then the triage", work, 2, []tracker.Issue{inside, outsider, outside}, []string{"dispatch a-1 fresh", "dispatch c-3 session"}},
		{"then the picks outside", work, 3, []tracker.Issue{inside, outsider, outside}, []string{"dispatch a-1 fresh", "dispatch c-3 session", "dispatch c-2 fresh"}},
		{"nothing ready inside", work, 1, []tracker.Issue{outsider, outside}, []string{"dispatch c-3 session"}},
		{"none triages first", worklog.Profile{}, 1, []tracker.Issue{inside, outsider, outside}, []string{"dispatch c-3 session"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			cfg := roomyCfg("acme/a", "me/c")
			cfg.Dispatch.Max = tt.max
			n := &notes{}
			if err := (Pass{Notes: n, GitHub: triageGH(t, tt.issues...), Profile: tt.profile}).Run(t.Context(), cfg); err != nil {
				t.Fatal(err)
			}
			if got := dispatched(n); !slices.Equal(got, tt.want) {
				t.Errorf("dispatched %q, want %q", got, tt.want)
			}
		})
	}
}

// The reviews that hold the picks hold no triage, outside the profile either.
func TestProfileTriageOutsideWhilePicksAreHeld(t *testing.T) {
	t.Parallel()
	outsider := newIssue(1, "ann")
	outsider.Ref = tracker.Ref{Repo: "me/c", N: 3}
	cfg, limit := roomyCfg("acme/a", "me/c"), 1
	cfg.Dispatch.MaxInReview = &limit
	n := &notes{day: worklog.Day{Items: []worklog.Item{inReview("acme/a", "a-9", 9)}}}
	if err := (Pass{Notes: n, GitHub: triageGH(t, ready("acme/a", 1), outsider), Profile: work}).Run(t.Context(), cfg); err != nil {
		t.Fatal(err)
	}
	if got := dispatched(n); !slices.Equal(got, []string{"dispatch c-3 session"}) {
		t.Errorf("dispatched %q", got)
	}
}

// The projects outside the profile are in turn too when nothing inside can start.
func TestProfileTriageOutsideTakesTurns(t *testing.T) {
	t.Parallel()
	var issues []tracker.Issue
	for i, repo := range []string{"acme/a", "me/c", "me/d"} {
		is := newIssue(1, "ann")
		is.Ref = tracker.Ref{Repo: repo, N: i + 1}
		issues = append(issues, is)
	}
	gh, ready := triageGH(t, issues...), readystate.Open("", time.Now())
	cfg := roomyCfg("acme/a", "me/c", "me/d")
	cfg.Projects["acme/a"].Dispatch.Max = 0 // at its cap
	var first []string
	for range 3 {
		n := &notes{}
		if err := (Pass{Notes: n, GitHub: gh, Ready: ready, Profile: work}).Run(t.Context(), cfg); err != nil {
			t.Fatal(err)
		}
		first = append(first, dispatched(n)[0])
	}
	if want := []string{"dispatch c-2 session", "dispatch d-3 session", "dispatch c-2 session"}; !slices.Equal(first, want) {
		t.Errorf("first of each pass %q, want %q", first, want)
	}
}

// Triage takes the profile's projects first, in turn among themselves, and an objective's issue
// before them.
func TestProfileRanksTriage(t *testing.T) {
	t.Parallel()
	issue := func(repo string, n int) tracker.Issue {
		is := newIssue(1, "ann")
		is.Ref = tracker.Ref{Repo: repo, N: n}
		return is
	}
	repos := []string{"acme/a", "acme/b", "me/c", "me/d"}
	gh := triageGH(t, issue("acme/a", 1), issue("acme/b", 2), issue("me/c", 3), issue("me/d", 4))
	ready := readystate.Open("", time.Now())
	pass := func(day worklog.Day) []string {
		t.Helper()
		n := &notes{day: day}
		if err := (Pass{Notes: n, GitHub: gh, Ready: ready, Profile: work}).Run(t.Context(), roomyCfg(repos...)); err != nil {
			t.Fatal(err)
		}
		return dispatched(n)
	}
	a, b := "dispatch a-1 session", "dispatch b-2 session"
	for i, want := range [][]string{{a, b}, {b, a}, {a, b}} {
		if got := pass(worklog.Day{}); !slices.Equal(got, want) {
			t.Errorf("pass %d dispatched %q, want %q", i, got, want)
		}
	}
	if got := pass(objective("settle me/d#4")); len(got) != 2 || got[0] != "dispatch d-4 session" {
		t.Errorf("with an objective, dispatched %q", got)
	}
}

// Off lists and starts nothing, a triage or a pick, while a PR that needs its agent is unblocked and
// a triage that stopped is brought to the developer.
func TestOffStartsNothingNew(t *testing.T) {
	t.Parallel()
	gh := triageGH(t, ready("o/r", 1), newIssue(2, "ann"))
	stopped := triageRecord(3, "IN_PROGRESS", "")
	stopped.Dispatch = &vocab.Marker{Pane: "s/idle"}
	// Its agent is done once it labelled the issue, which this pass does not read.
	which := triageRecord(4, "IN_PROGRESS", "")
	which.ID, which.Dispatch = "which-repo-acme-eng-4", &vocab.Marker{Pane: "s/idle"}
	n := &notes{day: worklog.Day{Items: []worklog.Item{inReview("o/r", "r-5", 5), stopped, which}}}
	rv := &reviews{prs: map[string][]automerge.Open{"o/r": {pr(5, "sha1")}}, checks: map[string][]automerge.Check{"sha1": {red("lint")}}}
	var out bytes.Buffer
	p := Pass{Notes: n, GitHub: gh, Reviews: rv, Agents: &agents{status: map[string]string{"s/idle": "idle"}}, Out: &out, Profile: worklog.Profile{Name: "off"}}
	if err := p.Run(t.Context(), triageCfg(9, "o/r")); err != nil {
		t.Fatal(err)
	}
	if got := dispatched(n); !slices.Equal(got, []string{"dispatch r-5 fresh instruction"}) {
		t.Errorf("dispatched %q\n%s", got, &out)
	}
	if !strings.Contains(strings.Join(n.log, "\n"), "transition r-3 WAITING") {
		t.Errorf("the stopped triage was left: %q", n.log)
	}
	if strings.Contains(strings.Join(n.log, "\n"), "which-repo") {
		t.Errorf("a which-repo triage was moved unread: %q", n.log)
	}
}

// A triage that starts after the unblocks records what it answers in a Part of its own, not over the one
// an unblock of its project just made.
func TestProfileTriageOutsideKeepsTheUnblocksPart(t *testing.T) {
	t.Parallel()
	is := newIssue(1, "ann")
	is.Comments = []tracker.Comment{said("ann", "> *This was generated by AI during triage.*\n\nWhich?"), said("ann", "approve")}
	n := &notes{day: worklog.Day{Items: []worklog.Item{inReview("o/r", "r-5", 5), triageRecord(1, "WAITING", "question: which?")}}}
	rv := &reviews{prs: map[string][]automerge.Open{"o/r": {pr(5, "sha1")}}, checks: map[string][]automerge.Check{"sha1": {red("lint")}}}
	if err := (Pass{Notes: n, GitHub: triageGH(t, is), Reviews: rv, Profile: work}).Run(t.Context(), roomyCfg("o/r")); err != nil {
		t.Fatal(err)
	}
	if len(n.parts) != 2 || n.parts[0].Title != PartTitle || n.parts[1].Title != TriagePartTitle || n.parts[0].N == n.parts[1].N {
		t.Errorf("parts %+v", n.parts)
	}
}
