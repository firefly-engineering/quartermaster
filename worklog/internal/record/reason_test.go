package record

import (
	"slices"
	"testing"

	"github.com/firefly-engineering/quartermaster/internal/vocab"
	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
)

// Every reason a record waits for, as a move to WAITING writes it, and what refresh and the views
// do for it: refresh reads the report again (reads), the dashboard's *Waiting on you* and
// attention list it (waits), *Next*, *Quick feedback* and *Design session* list it (asks).
func TestEveryReason(t *testing.T) {
	t.Parallel()
	tests := []struct {
		summary            string
		want               Phase
		reads, waits, asks bool
		reason             string
	}{
		{"question: which repo?", PhaseQuestion, true, true, true, "which repo?"},
		{"stuck: no repo", PhaseStuck, true, true, true, "no repo"},
		{"stalled: worker idle in pane w1/p1", PhaseStalled, true, true, true, "worker idle in pane w1/p1"},
		{"stalled: report skipped: no; worker idle in pane w1/p1", PhaseRefusedReport, true, true, true, "report skipped: no; worker idle in pane w1/p1"},
		{"worker exited: pane w1/p1 is gone", PhaseExited, true, true, true, "pane w1/p1 is gone"},
		{"publish refused: deny: x", PhaseRefused, false, true, false, "deny: x"},
		{"review before publishing: deny: x", PhaseRefused, false, true, false, "deny: x"},
		{"escalated from x; stuck: no", "", false, false, false, "escalated from x; stuck: no"},
		{"on a call", "", false, false, false, "on a call"},
	}
	var covered []Phase
	for _, tt := range tests {
		covered = append(covered, tt.want)
		t.Run(tt.summary, func(t *testing.T) {
			t.Parallel()
			r := &Record{State: note.InProgress, AgentRun: AgentRun{Phase: PhaseWorking}}
			if err := r.Move(note.Waiting, tt.summary, "2026-12-25"); err != nil {
				t.Fatal(err)
			}
			r.settle(nil)
			check := func(when, reason string) {
				t.Helper()
				if r.Phase != tt.want || r.Phase.Traits().ReadsReport != tt.reads || r.WaitsOnDeveloper() != tt.waits || r.Asks() != tt.asks || r.Reason() != reason {
					t.Errorf("%s: phase %q, reads %v, waits %v, asks %v, reason %q", when,
						r.Phase, r.Phase.Traits().ReadsReport, r.WaitsOnDeveloper(), r.Asks(), r.Reason())
				}
				if (r.WaitingSince != "") != tt.waits {
					t.Errorf("%s: waiting_since %q", when, r.WaitingSince)
				}
			}
			check("moved", tt.reason)
			if tt.want == "" {
				return
			}
			// Rewording changes no behaviour.
			if err := r.Move(note.Waiting, "reworded", "2026-12-25"); err != nil {
				t.Fatal(err)
			}
			r.settle(nil)
			check("restated", "reworded")
		})
	}
	// The other phases are no reason to wait.
	for _, p := range vocab.Phases() {
		other := []Phase{PhaseWorking, PhaseAwaiting, PhaseReview, PhasePublished}
		if !slices.Contains(covered, p) && !slices.Contains(other, p) {
			t.Errorf("phase %s is not covered", p)
		}
	}
	if want := []string{QuestionPrefix, StuckPrefix, StalledPrefix, ExitedPrefix}; !slices.Equal(AskedPrefixes, want) {
		t.Errorf("AskedPrefixes = %q, want %q", AskedPrefixes, want)
	}
}

// A restate that gives another reason changes the phase; a refused publish stays one.
func TestRestateWithAnotherReason(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		kind    Kind
		from    Phase
		summary string
		want    Phase
	}{
		{"triage answered", KindTriage, PhaseQuestion, "answer: this one", ""},
		{"answer elsewhere", KindIssue, PhaseQuestion, "answer: this one", PhaseQuestion},
		{"escalated", KindIssue, PhaseStuck, "escalated from x; stuck: no", ""},
		{"stalled, then stuck", KindIssue, PhaseStalled, "stuck: no", PhaseStuck},
		{"exited, then asks", KindIssue, PhaseExited, "question: which?", PhaseQuestion},
		{"refused", KindIssue, PhaseRefused, "question: which?", PhaseRefused},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			r := &Record{Kind: tt.kind, State: note.Waiting, AgentRun: AgentRun{Phase: tt.from}}
			if err := r.Move(note.Waiting, tt.summary, "2026-12-25"); err != nil {
				t.Fatal(err)
			}
			r.settle(nil)
			if r.Phase != tt.want {
				t.Errorf("phase %q, want %q", r.Phase, tt.want)
			}
		})
	}
}
