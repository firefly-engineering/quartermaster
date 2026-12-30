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
