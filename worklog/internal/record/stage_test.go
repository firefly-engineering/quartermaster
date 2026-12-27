package record

import (
	"slices"
	"strings"
	"testing"

	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
	"github.com/firefly-engineering/quartermaster/worklog/internal/runlog"
)

// The stage is a key of the record: read, written and refused when it is none.
func TestStageKey(t *testing.T) {
	t.Parallel()
	r, err := Parse("a", []byte("---\nstate: IN_PROGRESS\nstage: respond\n---\n"))
	if err != nil || r.Stage != StageRespond {
		t.Fatalf("%+v, %v", r, err)
	}
	r.Stage = StageReview
	b, err := r.Bytes()
	if err != nil || !strings.Contains(string(b), "\nstage: review\n") {
		t.Errorf("%s, %v", b, err)
	}
	if _, err := Parse("a", []byte("---\nstate: TODO\nstage: deploy\n---\n")); err == nil {
		t.Error("an unknown stage was read")
	}
}

// A claim drops the stage, a dispatch sets the first, a wait keeps it, and a close keeps it only
// on a published run.
func TestStageAcrossMoves(t *testing.T) {
	t.Parallel()
	r := &Record{State: note.Todo, AgentRun: AgentRun{Stage: StagePublish}}
	if err := r.Claim("go", "2026-12-25"); err != nil || r.Stage != "" {
		t.Fatalf("claimed: %q, %v", r.Stage, err)
	}
	r.StartRun()
	if r.Stage != StageImplement {
		t.Fatalf("dispatched: %q", r.Stage)
	}
	for _, c := range []struct {
		to    note.State
		phase Phase
		want  Stage
	}{
		{note.Waiting, PhaseWorking, StageImplement},
		{note.InProgress, PhaseQuestion, StageImplement},
		{note.Done, PhaseWorking, ""},
	} {
		r.Phase = c.phase
		if err := r.Move(c.to, "because", "2026-12-25"); err != nil || r.Stage != c.want {
			t.Fatalf("to %s: %q, %v", c.to, r.Stage, err)
		}
	}
	published := &Record{State: note.InReview, AgentRun: AgentRun{Phase: PhasePublished, Stage: StagePublish}}
	if err := published.Move(note.Done, "merged", "2026-12-25"); err != nil || published.Stage != StagePublish {
		t.Errorf("published: %q, %v", published.Stage, err)
	}
}

// The rounds and recommendations are keys of the record, every text quoted; a claim and a close of
// an unpublished run drop them.
func TestReviewRounds(t *testing.T) {
	t.Parallel()
	r := &Record{ID: "a", State: note.Todo}
	want := []runlog.ReviewItem{{Round: 1, Answer: runlog.AnswerDeclined, Reason: "no: it's\nfine",
		Recommendation: runlog.Recommendation{Class: runlog.Advice, File: "a.go", Line: 3, Text: "#rename: \"x\""}}}
	r.ReviewRound, r.Recommendations, r.AdviceNotKept = 2, want, 3
	b, err := r.Bytes()
	if err != nil {
		t.Fatal(err)
	}
	got, err := Parse("a", b)
	if err != nil || got.ReviewRound != 2 || got.AdviceNotKept != 3 || !slices.Equal(got.Recommendations, want) {
		t.Fatalf("%+v, %v\n%s", got, err, b)
	}
	if again, err := got.Bytes(); err != nil || string(again) != string(b) {
		t.Errorf("rewritten:\n%s", again)
	}
	if err := got.SetProperty(KeyNotKept, "1"); err == nil {
		t.Error("the count can be set as a property")
	}
	for name, drop := range map[string]func(*Record) error{
		"claim": func(r *Record) error { return r.Claim("go", "2026-12-25") },
		"close": func(r *Record) error { return r.Move(note.Dropped, "no", "2026-12-25") },
	} {
		c := got.Clone()
		if err := drop(c); err != nil || c.ReviewRound != 0 || c.Recommendations != nil {
			t.Errorf("%s: %+v, %v", name, c, err)
		}
		b, err := c.Bytes()
		if err != nil || strings.Contains(string(b), "review_round") || strings.Contains(string(b), KeyNotKept) || strings.Contains(string(b), "recommendations") {
			t.Errorf("%s: %v\n%s", name, err, b)
		}
	}
}

// A final review whose advice was all left out is still a review on record.
func TestReviewedByAdviceNotKept(t *testing.T) {
	t.Parallel()
	r := &Record{ReviewRound: 2, Recommendations: []runlog.ReviewItem{{Round: 1, Answer: runlog.AnswerDone}}}
	if r.Reviewed() {
		t.Error("answered items alone are a review of the changes since")
	}
	if r.AdviceNotKept = 2; !r.Reviewed() {
		t.Error("the final review is not one")
	}
}

// The next run owes a review when it has the stage; one sent back also when the run before owed one, or
// was at one. A plain dispatch takes nothing over.
func TestNextOwesReview(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		was              AgentRun
		staged, sentBack bool
		want             bool
	}{
		{was: AgentRun{}, staged: true, want: true},
		{was: AgentRun{ReviewOwed: true, Stage: StageReview}},
		{was: AgentRun{ReviewOwed: true}, sentBack: true, want: true},
		{was: AgentRun{Stage: StageReview}, sentBack: true, want: true},
		{was: AgentRun{Stage: StageRespond}, sentBack: true, want: true},
		{was: AgentRun{Stage: StagePublish}, sentBack: true},
		{was: AgentRun{Stage: StageImplement}, sentBack: true},
	} {
		if got := c.was.NextOwesReview(c.staged, c.sentBack); got != c.want {
			t.Errorf("%+v: %v", c, got)
		}
	}
}
