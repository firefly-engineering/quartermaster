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
		{"question", Record{State: note.Waiting, AgentRun: AgentRun{Phase: PhaseQuestion}}, true},
		{"stuck", Record{State: note.Waiting, AgentRun: AgentRun{Phase: PhaseStuck}}, true},
		{"stalled", Record{State: note.Waiting, AgentRun: AgentRun{Phase: PhaseStalled}}, true},
		{"refused", Record{State: note.Waiting, Summary: "publish refused: deny: x", AgentRun: AgentRun{Phase: PhaseRefused}}, true},
		{"refused, whatever its state", Record{State: note.InProgress, AgentRun: AgentRun{Phase: PhaseRefused}}, true},
		{"blocked", Record{State: note.InProgress, AgentRun: AgentRun{Blocked: true}}, true},
		{"exited", Record{State: note.Waiting, AgentRun: AgentRun{Phase: PhaseExited}}, true},
		{"a summary alone", Record{State: note.Waiting, Summary: "question: which?"}, false},
		{"done", Record{State: note.Done, AgentRun: AgentRun{Phase: PhaseQuestion, Blocked: true}}, false},
		{"event", Record{State: note.Waiting, Kind: KindEvent, AgentRun: AgentRun{Phase: PhaseStuck}}, false},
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
	if _, err := s.Create(ctx, "2026-12-24", "test", &Record{ID: "a", Kind: KindSend, AgentRun: AgentRun{Pane: "s/b"}}); err != nil {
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

func TestUnattendedFlag(t *testing.T) {
	t.Parallel()
	s := &Store{Engine: &engine.Engine{Repo: t.TempDir()}}
	ctx := context.Background()
	if _, err := s.Create(ctx, "2026-12-26", "test", &Record{ID: "u", Kind: KindIssue, State: note.InProgress, AgentRun: AgentRun{Pane: "s/b", Unattended: true}}); err != nil {
		t.Fatal(err)
	}
	got, err := s.Get("u")
	if err != nil {
		t.Fatal(err)
	}
	if !got.Unattended {
		t.Fatalf("Unattended not persisted: %+v", got)
	}
	if err := got.SetProperty(KeyUnattended, "true"); err == nil {
		t.Error("SetProperty accepted known key unattended")
	}
	// Dropping pane clears Unattended.
	if _, err := s.Update(ctx, "2026-12-26", "test", "u", func(r *Record) error { r.Pane = ""; return nil }); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.Get("u"); got.Unattended {
		t.Errorf("Unattended kept without pane: %+v", got)
	}
	// Claim resets Unattended and Blocked unless mark sets them; Unclaim restores them.
	if _, err := s.Update(ctx, "2026-12-26", "test", "u", func(r *Record) error {
		r.State, r.Pane, r.Blocked, r.Unattended = note.Waiting, "s/b", true, true
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	var prev []*Record
	if _, err := s.Mutate(ctx, "2026-12-26", "test", func(tx *Tx) (string, error) {
		var err error
		prev, err = tx.Claim("u", "by hand", "2026-12-26", func(r *Record) { r.SetPane("s/b2", "") })
		return "claim", err
	}); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.Get("u"); got.Unattended || got.Blocked {
		t.Errorf("Claim kept prior Unattended or Blocked: %+v", got)
	}
	if err := s.Unclaim(ctx, "2026-12-26", "test", prev); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.Get("u"); !got.Unattended || !got.Blocked {
		t.Errorf("Unclaim did not restore Unattended and Blocked: %+v", got)
	}
	// Changing to a different pane clears Blocked; setting the same pane keeps it.
	r := &Record{AgentRun: AgentRun{Pane: "s/b1", Blocked: true}}
	r.SetPane("s/b1", "")
	if !r.Blocked {
		t.Error("SetPane to the same pane cleared Blocked")
	}
	r.SetPane("s/b2", "")
	if r.Blocked {
		t.Error("SetPane to a different pane kept stale Blocked")
	}
}

// Leaving WAITING ends a refusal, and an old event keeps the day it was raised.
func TestRefusalAndOldEvent(t *testing.T) {
	t.Parallel()
	r := &Record{State: note.Waiting, Summary: "publish refused: deny: x", AgentRun: AgentRun{Phase: PhaseRefused}}
	if err := r.Move(note.InProgress, "fixing", "2026-12-24"); err != nil || r.Phase != "" {
		t.Errorf("moved: phase %q, %v", r.Phase, err)
	}
	e := &Record{State: note.Todo, Kind: KindEvent, Created: "2026-12-19"}
	e.settle(func() time.Time { return time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC) })
	if e.WaitingSince != "2026-12-19 00:00:00" {
		t.Errorf("event since %q", e.WaitingSince)
	}
}
