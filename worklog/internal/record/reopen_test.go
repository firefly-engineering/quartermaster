package record

import (
	"errors"
	"slices"
	"testing"

	"github.com/firefly-engineering/quartermaster/internal/vocab"
	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
)

// Every (kind, state) pair, and who may reopen it.
func TestCheckReopen(t *testing.T) {
	states := []note.State{note.Todo, note.InProgress, note.InReview, note.Waiting, note.Done, note.Dropped}
	all := []Requester{ByDeveloper, ByBosun, ByClaim, ByRefresh, ByRituals}
	dev := []Requester{ByDeveloper}
	type pair struct {
		kind  Kind
		state note.State
	}
	want := map[pair][]Requester{
		{KindIssue, note.Done}:       {ByDeveloper, ByBosun},
		{KindIssue, note.Dropped}:    dev,
		{KindBatch, note.Done}:       dev,
		{KindBatch, note.Dropped}:    dev,
		{KindDecision, note.Done}:    dev,
		{KindDecision, note.Dropped}: dev,
		{KindTriage, note.Done}:      {ByDeveloper, ByBosun, ByClaim, ByRefresh},
		{KindTriage, note.Dropped}:   dev,
		{KindRitual, note.Done}:      {ByDeveloper, ByRituals},
		{KindRitual, note.Dropped}:   dev,
		{KindEvent, note.Done}:       dev,
		{KindEvent, note.Dropped}:    dev,
		{KindSend, note.Done}:        dev,
		{KindSend, note.Dropped}:     dev,
		// a manual action: none
	}
	for _, kind := range vocab.Kinds() {
		for _, state := range states {
			for _, by := range all {
				r := &Record{ID: "x", Kind: kind, State: state, Summary: "why"}
				err := r.CheckReopen(by)
				if ok := slices.Contains(want[pair{kind, state}], by); ok != (err == nil) {
					t.Errorf("%s %s by %s: %v, want reopens %v", state, kind, by, err, ok)
				}
				if err != nil && !errors.Is(err, ErrNoReopen) {
					t.Errorf("%s %s: %v is not ErrNoReopen", state, kind, err)
				}
			}
		}
	}
	stalled := &Record{ID: "x", Kind: KindTriage, State: note.Waiting, Summary: "stalled: idle", Phase: PhaseStalled}
	for _, by := range all {
		if err := stalled.CheckReopen(by); (err == nil) != (by == ByDeveloper) {
			t.Errorf("stalled triage by %s: %v", by, err)
		}
	}
}

// bosun starts a reopened issue on its own, out of the batch it was in; the developer keeps it.
func TestReopenBatchMember(t *testing.T) {
	t.Parallel()
	for by, batch := range map[Requester]string{ByBosun: "", ByDeveloper: "b"} {
		r := &Record{ID: "x", Kind: KindIssue, State: note.Done, Batch: "b"}
		if err := r.Reopen(by, false); err != nil || r.Batch != batch {
			t.Errorf("%s: batch %q, %v", by, r.Batch, err)
		}
	}
}

func TestReopen(t *testing.T) {
	finished := func() *Record {
		return &Record{ID: "x", Kind: KindIssue, State: note.Done, Tier: "design", Summary: "s", Links: []string{"u"},
			Closed: "2026-10-01", Pane: "p", WS: "w", Model: "m", Harness: "h", Session: "se", Account: "a", Report: "r",
			Phase: PhaseRefused, Gate: "size", ReviewerStopped: "why", Forced: []string{"size"}, Blocked: true, LeftTriage: true, Acked: true, PR: "o/r#2", Branches: []string{"issue-1"}}
	}
	for _, open := range []bool{true, false} {
		r := finished()
		if err := r.Reopen(ByDeveloper, open); err != nil {
			t.Fatal(err)
		}
		if r.State != note.Todo || r.Summary+r.Closed+r.Pane+r.WS+r.Model+r.Harness+r.Session+r.Account+r.Report+string(r.Phase)+r.Gate+r.ReviewerStopped != "" ||
			r.Links != nil || r.Forced != nil || r.Blocked || r.LeftTriage || r.Acked || r.Tier != "design" {
			t.Errorf("open=%v: %+v", open, r)
		}
		if kept := r.PR != "" && r.Branches != nil; kept != open {
			t.Errorf("open=%v: pr %q branches %v", open, r.PR, r.Branches)
		}
	}
}
