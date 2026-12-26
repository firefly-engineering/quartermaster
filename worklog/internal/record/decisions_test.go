package record

import (
	"slices"
	"strings"
	"testing"

	"github.com/firefly-engineering/quartermaster/internal/decision"
	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
	"github.com/firefly-engineering/quartermaster/worklog/internal/runlog"
)

// The decisions a run asked are a key of the record, beside the developer's own. A write that
// changes none of them leaves the key as it reads.
func TestDecisionsKey(t *testing.T) {
	t.Parallel()
	const src = "---\nstate: IN_PROGRESS\nmine: 1 # kept\ndecisions:\n  - {name: worth_reworking, question: 'q?', answer: \"no\", probability: 0.9, backend: claude}\n---\n"
	r, err := Parse("a", []byte(src))
	if err != nil {
		t.Fatal(err)
	}
	first := runlog.Decision{Name: runlog.WorthReworking, Question: "q?", Answer: runlog.DecidedNo, Probability: 0.9, Backend: "claude"}
	if !slices.Equal(r.Decisions, []runlog.Decision{first}) {
		t.Fatalf("%+v", r.Decisions)
	}
	if b, err := r.Bytes(); err != nil || string(b) != src {
		t.Errorf("%s, %v", b, err)
	}
	second := runlog.Decision{Name: runlog.NothingNew, Round: 2, Question: "r?", Cause: decision.Unsure, Reason: `gemini: "no" at 0.6 is under the threshold 0.8`, Backend: "gemini"}
	c := r.Clone()
	c.Decisions = append(c.Decisions, second)
	b, err := c.Bytes()
	if err != nil || !strings.Contains(string(b), "mine: 1 # kept") {
		t.Fatalf("%s, %v", b, err)
	}
	back, err := Parse("a", b)
	if err != nil || !slices.Equal(back.Decisions, []runlog.Decision{first, second}) {
		t.Fatalf("%s: %+v, %v", b, back.Decisions, err)
	}
	if err := r.SetProperty(KeyDecisions, "x"); err == nil {
		t.Error("a known key was set as a property")
	}
}

// They are the run's: a new run, a reopen and a close of what was never published drop them, and a
// published run keeps them.
func TestDecisionsAreTheRuns(t *testing.T) {
	t.Parallel()
	asked := []runlog.Decision{{Name: runlog.WorthReworking, Question: "q?", Backend: "claude", Cause: decision.Capped}}
	for name, c := range map[string]struct {
		from  note.State
		phase Phase
		do    func(*Record) error
		keeps bool
	}{
		"claim":     {note.Waiting, PhaseQuestion, func(r *Record) error { return r.Claim("go", "2026-12-26") }, false},
		"reopen":    {note.Done, "", func(r *Record) error { return r.Reopen(ByDeveloper, false) }, false},
		"dropped":   {note.InProgress, PhaseWorking, func(r *Record) error { return r.Move(note.Dropped, "no", "2026-12-26") }, false},
		"published": {note.InReview, PhasePublished, func(r *Record) error { return r.Move(note.Done, "merged", "2026-12-26") }, true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := &Record{ID: "a", State: c.from, Kind: KindIssue, AgentRun: AgentRun{Phase: c.phase, Decisions: asked}}
			if err := c.do(r); err != nil || (len(r.Decisions) == 1) != c.keeps {
				t.Errorf("%+v, %v", r.Decisions, err)
			}
		})
	}
}
