package dispatch

import (
	"slices"
	"strings"
	"testing"

	"github.com/firefly-engineering/quartermaster/bosun/internal/automerge"
	"github.com/firefly-engineering/quartermaster/bosun/internal/events"
	"github.com/firefly-engineering/quartermaster/bosun/internal/worklog"
	"github.com/firefly-engineering/quartermaster/internal/tracker/trackertest"
	"github.com/firefly-engineering/quartermaster/internal/vocab"
)

// heldSink records what the pass reports of each project.
type heldSink struct{ of map[string][]string }

func (s heldSink) Raise(e events.Event) { s.of[e.Repo] = append(s.of[e.Repo], "raise "+string(e.Kind)) }
func (s heldSink) Clear(k events.Kind, repo string) {
	s.of[repo] = append(s.of[repo], "clear "+string(k))
}

// Nothing of a held project is listed, unblocked, triaged, picked or reported, while its running agents and
// its reviews count against the global caps.
func TestHeldProject(t *testing.T) {
	t.Parallel()
	running := worklog.Item{Repo: "o/held", ID: "held-1", State: vocab.InProgress, Dispatch: &vocab.Marker{Ws: "/w/held-1"}}
	for _, tt := range []struct {
		name        string
		max, review int
		items       []worklog.Item
		picked      bool
	}{
		{name: "room", max: 2, review: 9, items: []worklog.Item{running, inReview("o/held", "held-5", 5)}, picked: true},
		{name: "its agent fills the cap", max: 1, review: 9, items: []worklog.Item{running}},
		{name: "its review holds the picks", max: 9, review: 1, items: []worklog.Item{inReview("o/held", "held-5", 5)}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := trackertest.New(t)
			f.Add(ready("o/held", 7))
			f.Add(ready("o/r", 1))
			rv := &reviews{prs: map[string][]automerge.Open{"o/held": {pr(5, "sha1")}}, checks: map[string][]automerge.Check{"sha1": {red("lint")}}}
			n := &notes{day: worklog.Day{Items: tt.items}}
			cfg := ghCfg(tt.max, "o/held", "o/r")
			cfg.Dispatch.MaxInReview = &tt.review
			held := cfg.Projects["o/held"]
			held.Triage = true
			cfg.Projects["o/held"] = held
			s := heldSink{map[string][]string{}}
			var out strings.Builder
			if err := (Pass{Notes: n, GitHub: f, Reviews: rv, Out: &out, Events: s, Held: map[string]bool{"o/held": true}}).Run(t.Context(), cfg); err != nil {
				t.Fatal(err)
			}
			if got := slices.Contains(n.log, "dispatch r-1 fresh"); got != tt.picked {
				t.Errorf("o/r#1 picked = %v, want %v\n%s", got, tt.picked, out.String())
			}
			if strings.Contains(strings.Join(n.log, "\n"), "held-") {
				t.Errorf("the held project was worked on: %q", n.log)
			}
			if len(s.of["o/held"]) != 0 || len(s.of["o/r"]) == 0 {
				t.Errorf("events %v", s.of)
			}
		})
	}
}
