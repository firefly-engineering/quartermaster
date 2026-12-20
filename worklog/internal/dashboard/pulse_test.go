package dashboard

import (
	"strings"
	"testing"
	"time"

	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
)

func TestVerdict(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		c    Counts
		want string
	}{
		{"nothing at all", Counts{}, VerdictAFK},
		{"agents running, queue waiting", Counts{Running: 2, Queue: 3}, VerdictAFK},
		{"in review only", Counts{Running: 1, InReview: 4, Quick: 4}, VerdictQuick},
		{"a quick item", Counts{Running: 1, Quick: 1}, VerdictQuick},
		{"empty pipeline, queue blocked", Counts{Queue: 2}, VerdictQuick},
		{"empty pipeline, empty queue", Counts{}, VerdictAFK},
		{"deep beats quick", Counts{Running: 1, Quick: 5, Deep: 1}, VerdictDesign},
		{"deep with nothing running", Counts{Queue: 1, Deep: 1}, VerdictDesign},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := tt.c.Verdict(); got != tt.want {
				t.Errorf("verdict = %q, want %q", got, tt.want)
			}
		})
	}
}

func rec(state note.State, kind record.Kind, mut func(*record.Record)) *record.Record {
	r := &record.Record{State: state, Kind: kind}
	if mut != nil {
		mut(r)
	}
	return r
}

func TestCount(t *testing.T) {
	t.Parallel()
	rs := []*record.Record{
		rec(note.InProgress, record.KindIssue, func(r *record.Record) { r.WS = "/ws/a" }),
		rec(note.InProgress, record.KindIssue, func(r *record.Record) { r.WS = "/ws/b" }),
		rec(note.InProgress, record.KindIssue, nil), // a session dispatch: no fresh workspace
		rec(note.Todo, record.KindIssue, func(r *record.Record) { r.Route = "claude" }),
		rec(note.Todo, record.KindBatch, func(r *record.Record) { r.Route = "/mass-implement" }),
		rec(note.Todo, record.KindIssue, nil), // the backlog
		rec(note.InReview, record.KindIssue, nil),
		rec(note.Waiting, record.KindIssue, func(r *record.Record) { r.Summary = "question: which?" }),
		rec(note.Waiting, record.KindIssue, func(r *record.Record) { r.Summary = "stuck: no repo" }),
		rec(note.Waiting, record.KindIssue, func(r *record.Record) { r.Summary = "worker exited" }), // asks nothing
		rec(note.Todo, record.KindDecision, func(r *record.Record) { r.Tier = "design" }),
		rec(note.Todo, record.KindTriage, nil),
		rec(note.Todo, record.KindEvent, nil),
		rec(note.Done, record.KindDecision, nil), // finished
	}
	want := Counts{Running: 2, Queue: 2, InReview: 1, Quick: 4, Deep: 2}
	if got := Count(rs); got != want {
		t.Errorf("counts = %+v, want %+v", got, want)
	}
}

var at = time.Date(2026, 12, 20, 9, 30, 0, 0, time.UTC)

func TestRenderSaysEverythingInACalloutOfTheVerdict(t *testing.T) {
	t.Parallel()
	p := Pulse{
		Counts: Counts{Running: 2, Queue: 3, InReview: 1, Quick: 2, Deep: 0}, Cap: 4, At: at,
		Budgets: []Budget{
			{Account: "work", Windows: []Use{
				{Name: "5h", Used: 0.41, Elapsed: 0.62, Reset: time.Date(2026, 12, 20, 14, 0, 0, 0, time.UTC)},
				{Name: "weekly", Used: 0.1, Elapsed: 0.3, Reset: time.Date(2026, 12, 24, 0, 0, 0, 0, time.UTC)}}},
			{Account: "gem", Pool: "Gemini Models", Over: true, Windows: []Use{{Name: "5h", Used: 0.9, Elapsed: 0.2, Reset: at.Add(time.Hour)}}},
			{Account: "home", Unknown: "no reading kept:\npipe it"},
		},
	}
	want := `
> [!warning] quick unblock
> **Pipeline** 2/4 agents running · 3 queued · 1 in review
> **On you** 2 quick · 0 deep
> **Budgets**
> - work: 5h 40% used of 60% elapsed, resets 2026-12-20 14:00 UTC; weekly 10% used of 30% elapsed, resets 2026-12-24 00:00 UTC
> - gem (Gemini Models): 5h 90% used of 20% elapsed, resets 2026-12-20 10:30 UTC ⚠ ahead of pace
> - home: unknown (no reading kept: pipe it)
> Updated 2026-12-20 09:30 UTC
`
	if got := p.Render(); got != want {
		t.Errorf("render:\n%s\nwant:\n%s", got, want)
	}
	for v, typ := range map[string]string{VerdictAFK: "success", VerdictQuick: "warning", VerdictDesign: "danger"} {
		if callouts[v] != typ {
			t.Errorf("callout of %q = %q", v, callouts[v])
		}
	}
	if got := (Pulse{At: at}).Render(); !strings.Contains(got, "[!success] AFK ok") || !strings.Contains(got, "0/- agents") || !strings.Contains(got, "none configured") {
		t.Errorf("empty render:\n%s", got)
	}
}

func TestWithPulseWritesOnlyBetweenTheMarkers(t *testing.T) {
	t.Parallel()
	page := Page()
	block := Pulse{At: at}.Render()
	got, changed := WithPulse(page, block)
	if !changed {
		t.Fatal("the empty block was not replaced")
	}
	if !strings.HasPrefix(string(got), string(page[:strings.Index(string(page), PulseStart)+len(PulseStart)])) ||
		!strings.Contains(string(got), block+PulseEnd) || !strings.HasSuffix(string(got), string(page[strings.Index(string(page), PulseEnd):])) {
		t.Errorf("the page changed outside the block:\n%s", got)
	}
	// The same pulse a minute later is no change; a different one is.
	later := Pulse{At: at.Add(time.Minute)}.Render()
	if again, changed := WithPulse(got, later); changed || string(again) != string(got) {
		t.Errorf("a new time alone rewrote the block:\n%s", again)
	}
	if _, changed := WithPulse(got, Pulse{Counts: Counts{Deep: 1}, At: at}.Render()); !changed {
		t.Error("a different verdict did not rewrite the block")
	}
	// What the regeneration keeps is what WithPulse wrote.
	if kept := PageKeeping(got); string(kept) != string(got) {
		t.Errorf("PageKeeping dropped the pulse:\n%s", kept)
	}
	// A page the developer laid out with no markers is left alone.
	if mine, changed := WithPulse([]byte("# mine\n"), block); changed || string(mine) != "# mine\n" {
		t.Errorf("a page with no markers: %q %v", mine, changed)
	}
}

// Percentages are shown in steps, so a window's slow progress is not a change to commit.
func TestRenderRoundsToSteps(t *testing.T) {
	t.Parallel()
	mk := func(elapsed float64) string {
		return Pulse{At: at, Budgets: []Budget{{Account: "a", Windows: []Use{{Name: "5h", Used: 0.5, Elapsed: elapsed, Reset: at.Add(time.Hour)}}}}}.Render()
	}
	if _, changed := WithPulse(append([]byte(PulseStart), append([]byte(mk(0.61)), PulseEnd...)...), mk(0.62)); changed {
		t.Error("61% to 62% elapsed rewrote the block")
	}
	if _, changed := WithPulse(append([]byte(PulseStart), append([]byte(mk(0.61)), PulseEnd...)...), mk(0.66)); !changed {
		t.Error("61% to 66% elapsed did not rewrite the block")
	}
}
