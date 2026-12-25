package record

import (
	"context"
	"testing"
	"time"

	"github.com/firefly-engineering/quartermaster/worklog/internal/engine"
	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
)

func TestWaitsOnDeveloper(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		r    Record
		want bool
	}{
		{"question", Record{State: note.Waiting, Summary: "question: which?"}, true},
		{"stuck", Record{State: note.Waiting, Summary: "stuck: no repo"}, true},
		{"stalled", Record{State: note.Waiting, Summary: "stalled: idle"}, true},
		{"refused", Record{State: note.Waiting, Summary: "publish refused: deny: x", Phase: PhaseRefused}, true},
		{"refused, whatever its state", Record{State: note.InProgress, Phase: PhaseRefused}, true},
		{"blocked", Record{State: note.InProgress, Blocked: true}, true},
		{"exited", Record{State: note.Waiting, Summary: "worker exited: pane w1/p1 is gone", Phase: PhaseExited}, true},
		{"other summary", Record{State: note.Waiting, Summary: "worker exited"}, false},
		{"done", Record{State: note.Done, Summary: "question: which?", Blocked: true}, false},
		{"event", Record{State: note.Waiting, Kind: KindEvent, Summary: "stuck: x"}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := tt.r.WaitsOnDeveloper(); got != tt.want {
				t.Errorf("WaitsOnDeveloper = %v, want %v", got, tt.want)
			}
		})
	}
}

// A write stamps when a record starts to wait, keeps that time while it does, and drops it
// (and `blocked`) once it no longer does.
func TestWritesKeepWaitingSince(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	s := &Store{Engine: &engine.Engine{Repo: t.TempDir()}, Now: func() time.Time { return now }}
	ctx := context.Background()
	if _, err := s.Create(ctx, "2026-12-24", "test", &Record{ID: "a", Kind: KindSend, Pane: "s/b"}); err != nil {
		t.Fatal(err)
	}
	step := func(mut func(*Record)) *Record {
		t.Helper()
		if _, err := s.Update(ctx, "2026-12-24", "test", "a", func(r *Record) error { mut(r); return nil }); err != nil {
			t.Fatal(err)
		}
		r, err := s.Get("a")
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	if r := step(func(r *Record) { r.Blocked = true }); r.WaitingSince != "2026-12-24 10:00:00" || !r.Blocked {
		t.Fatalf("blocked: %+v", r)
	}
	now = now.Add(time.Hour)
	if r := step(func(r *Record) { r.Title = "t" }); r.WaitingSince != "2026-12-24 10:00:00" {
		t.Errorf("an unrelated write moved waiting_since to %q", r.WaitingSince)
	}
	if r := step(func(r *Record) { r.Blocked = false }); r.WaitingSince != "" || r.Blocked {
		t.Errorf("unblocked: %+v", r)
	}
	step(func(r *Record) { r.Blocked = true })
	if r := step(func(r *Record) { r.Pane = "" }); r.Blocked || r.WaitingSince != "" {
		t.Errorf("a record with no pane is not blocked: %+v", r)
	}
	if r := step(func(r *Record) { r.Kind = KindEvent }); r.WaitingSince != "2026-12-24 11:00:00" {
		t.Errorf("an open event has a time: %+v", r)
	}
	if r := step(func(r *Record) { r.State = note.Done }); r.WaitingSince != "" {
		t.Errorf("done: %+v", r)
	}
}

// Leaving WAITING ends a refusal, and an old event keeps the day it was raised.
func TestRefusalAndOldEvent(t *testing.T) {
	t.Parallel()
	r := &Record{State: note.Waiting, Summary: "publish refused: deny: x", Phase: PhaseRefused}
	if err := r.Move(note.InProgress, "fixing", "2026-12-24"); err != nil || r.Phase != "" {
		t.Errorf("moved: phase %q, %v", r.Phase, err)
	}
	e := &Record{State: note.Todo, Kind: KindEvent, Created: "2026-12-19"}
	e.settle(func() time.Time { return time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC) })
	if e.WaitingSince != "2026-12-19 00:00:00" {
		t.Errorf("event since %q", e.WaitingSince)
	}
}
