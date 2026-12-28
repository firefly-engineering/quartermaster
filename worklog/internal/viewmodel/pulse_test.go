package viewmodel

import (
	"testing"
	"time"

	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
)

func TestUsePastMark(t *testing.T) {
	t.Parallel()
	reset := time.Date(2026, 12, 20, 14, 0, 0, 0, time.UTC)
	tests := []struct {
		name string
		use  Use
		want bool
	}{
		{"under mark", Use{Name: "weekly", Used: 0.14, Elapsed: 0.18, Reset: reset}, false},
		{"at mark", Use{Name: "5h", Used: 0.5, Elapsed: 0.5, Reset: reset}, false},
		{"past mark", Use{Name: "5h", Used: 0.62, Elapsed: 0.5, Reset: reset}, true},
		{"zero with reset", Use{Name: "5h", Used: 0, Elapsed: 0.2, Reset: reset}, false},
		{"full past mark", Use{Name: "weekly", Used: 1, Elapsed: 0.75, Reset: reset}, true},
		{"full at end of window", Use{Name: "weekly", Used: 1, Elapsed: 1, Reset: reset}, false},
		{"no reset time", Use{Name: "5h", Used: 0.5, Elapsed: 0}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := tt.use.PastMark(); got != tt.want {
				t.Errorf("PastMark() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestUseResetPassed(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 20, 14, 0, 0, 0, time.UTC)
	tests := []struct {
		name string
		use  Use
		want bool
	}{
		{"no reset time", Use{Name: "5h", Used: 0}, false},
		{"future reset", Use{Name: "5h", Used: 0.62, Elapsed: 0.5, Reset: now.Add(time.Second)}, false},
		{"at reset", Use{Name: "5h", Used: 0.62, Elapsed: 0.5, Reset: now}, true},
		{"past reset", Use{Name: "5h", Used: 0.62, Elapsed: 0.5, Reset: now.Add(-time.Minute)}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := tt.use.ResetPassed(now); got != tt.want {
				t.Errorf("ResetPassed() = %v, want %v", got, tt.want)
			}
		})
	}
}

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
		{"a blocked pane", Counts{Running: 1, OnYou: 1}, VerdictQuick},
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
		rec(note.Waiting, record.KindIssue, func(r *record.Record) { r.Phase = record.PhaseQuestion }),
		rec(note.Waiting, record.KindIssue, func(r *record.Record) { r.Phase = record.PhaseStuck }),
		rec(note.Waiting, record.KindIssue, func(r *record.Record) { r.Phase = record.PhaseExited }),
		rec(note.Todo, record.KindDecision, func(r *record.Record) { r.Tier = "design" }),
		rec(note.Todo, record.KindTriage, nil),
		rec(note.Todo, record.KindEvent, nil),
		rec(note.Done, record.KindDecision, nil), // finished
		rec(note.InProgress, record.KindIssue, func(r *record.Record) { r.Blocked, r.Pane = true, "s/b" }),
		rec(note.Waiting, record.KindIssue, func(r *record.Record) {
			r.Summary, r.Phase = "publish refused: deny: x", record.PhaseRefused
		}),
	}
	want := Counts{Running: 2, Queue: 2, InReview: 1, Quick: 5, Deep: 2, OnYou: 5}
	if got := Count(rs); got != want {
		t.Errorf("counts = %+v, want %+v", got, want)
	}
}

// Running counts the same agents bosun's caps do (ADR 0028): IN_PROGRESS with a checkout, and
// either no phase or one whose traits say an agent runs.
func TestCountRunningByPhase(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		ws    string
		phase record.Phase
		want  int
	}{
		{"checkout, no phase", "/ws/a", "", 1},
		{"checkout, working", "/ws/a", record.PhaseWorking, 1},
		{"checkout, review", "/ws/a", record.PhaseReview, 1},
		{"checkout, awaiting", "/ws/a", record.PhaseAwaiting, 0},
		{"checkout, refused", "/ws/a", record.PhaseRefused, 0},
		{"no checkout, no phase", "", "", 0},
		{"no checkout, working", "", record.PhaseWorking, 0},
		{"no checkout, review", "", record.PhaseReview, 0},
		{"no checkout, awaiting", "", record.PhaseAwaiting, 0},
		{"no checkout, refused", "", record.PhaseRefused, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			r := rec(note.InProgress, record.KindIssue, func(r *record.Record) {
				r.WS = tt.ws
				r.Phase = tt.phase
			})
			if got := Count([]*record.Record{r}).Running; got != tt.want {
				t.Errorf("Running = %d, want %d", got, tt.want)
			}
		})
	}
}
