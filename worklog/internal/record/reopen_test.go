package record

import (
	"errors"
	"testing"

	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
)

// The table itself is vocab's, tested there: here, that a record's own state, kind, phase and
// checkbox reach it, and what a refusal is.
func TestCheckReopen(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name string
		r    Record
		by   Requester
		ok   bool
	}{
		{"done issue", Record{Kind: KindIssue, State: note.Done}, ByBosun, true},
		{"done record with no kind", Record{State: note.Done}, ByBosun, true},
		{"dropped issue", Record{Kind: KindIssue, State: note.Dropped}, ByBosun, false},
		{"done event", Record{Kind: KindEvent, State: note.Done}, ByBosun, false},
		{"ticked", Record{Kind: KindIssue, State: note.Done, Done: true}, ByDeveloper, false},
		{"stalled triage", Record{Kind: KindTriage, State: note.Waiting, AgentRun: AgentRun{Phase: PhaseStalled}}, ByDeveloper, true},
		{"asking triage", Record{Kind: KindTriage, State: note.Waiting, AgentRun: AgentRun{Phase: PhaseQuestion}}, ByDeveloper, false},
	} {
		if err := tt.r.CheckReopen(tt.by); (err == nil) != tt.ok || err != nil && !errors.Is(err, ErrNoReopen) {
			t.Errorf("%s by %s: %v, want reopenable %v or ErrNoReopen", tt.name, tt.by, err, tt.ok)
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
			Closed: "2026-10-01", AgentRun: AgentRun{Pane: "p", WS: "w", Model: "m", Harness: "h", Session: "se", Account: "a", Report: "r", Phase: PhaseRefused, Gate: "size", ReviewerStopped: "why", Forced: []string{"size"}, Blocked: true, Unattended: true, Branches: []string{"issue-1"}}, LeftTriage: true, Acked: true, PR: "o/r#2"}
	}
	for _, open := range []bool{true, false} {
		r := finished()
		if err := r.Reopen(ByDeveloper, open); err != nil {
			t.Fatal(err)
		}
		if r.State != note.Todo || r.Summary+r.Closed+r.Pane+r.WS+r.Model+r.Harness+r.Session+r.Account+r.Report+string(r.Phase)+r.Gate+r.ReviewerStopped != "" ||
			r.Links != nil || r.Forced != nil || r.Blocked || r.Unattended || r.LeftTriage || r.Acked || r.Tier != "design" {
			t.Errorf("open=%v: %+v", open, r)
		}
		if kept := r.PR != "" && r.Branches != nil; kept != open {
			t.Errorf("open=%v: pr %q branches %v", open, r.PR, r.Branches)
		}
	}
}
