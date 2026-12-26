package record

import (
	"reflect"
	"slices"
	"testing"

	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
	"github.com/firefly-engineering/quartermaster/worklog/internal/runlog"
)

func item(round, line int) runlog.ReviewItem {
	return runlog.ReviewItem{Round: round, Answer: runlog.AnswerDone,
		Recommendation: runlog.Recommendation{Class: runlog.Advice, File: "a.go", Line: line, Text: "say: \"more\""}}
}

func withHistory(state note.State) *Record {
	return &Record{ID: "r-1", Kind: KindIssue, State: state, Summary: "s", PR: "o/r#2", AgentRun: AgentRun{Branches: []string{"issue-1"}, ReviewRound: 2, AdviceNotKept: 4, Earlier: []runlog.ReviewItem{item(1, 1)}, Recommendations: []runlog.ReviewItem{item(1, 2), item(2, 3)}, Rework: &runlog.Rework{Outcome: runlog.ReworkAdopted, Report: "abc"}, Decisions: []runlog.Decision{{Name: runlog.NothingNew, Round: 2, Question: "q?", Answer: runlog.DecidedYes, Probability: 0.9, Backend: "claude"}}}}
}

// kept reports whether r's history is what withHistory's becomes when a new loop starts.
func kept(r *Record) bool {
	return r.ReviewRound == 0 && r.AdviceNotKept == 0 && r.Recommendations == nil && r.Decisions == nil && r.Rework != nil &&
		slices.Equal(r.Earlier, []runlog.ReviewItem{item(1, 1), item(1, 2), item(2, 3)})
}

func cleared(r *Record) bool {
	return r.ReviewRound == 0 && r.AdviceNotKept == 0 && r.Recommendations == nil && r.Rework == nil && r.Earlier == nil && r.Decisions == nil
}

// A claim starts a new loop and keeps the history, but for a backlog record with nothing pushed.
func TestClaimHistory(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		state    note.State
		branches []string
		want     func(*Record) bool
	}{
		{note.InReview, []string{"issue-1"}, kept},
		{note.Waiting, nil, kept}, // refused before its first publish
		{note.Todo, []string{"issue-1"}, kept},
		{note.Todo, nil, cleared},
	} {
		r := withHistory(c.state)
		r.Branches = c.branches
		if err := r.Claim("go", day); err != nil || !c.want(r) {
			t.Errorf("%s, branches %v: %+v, %v", c.state, c.branches, r, err)
		}
	}
}

// Every outcome a rework has survives a claim, and one still at work does not.
func TestClaimKeepsSettledRework(t *testing.T) {
	t.Parallel()
	for outcome, keeps := range map[string]bool{runlog.ReworkAdopted: true, runlog.ReworkKept: true, runlog.ReworkRefused: true, "": false} {
		r := withHistory(note.Waiting)
		r.Rework.Outcome = outcome
		if r.KeepsRework() != keeps {
			t.Errorf("%q: KeepsRework is %v", outcome, !keeps)
		}
		if err := r.Claim("go", day); err != nil || (r.Rework != nil) != keeps {
			t.Errorf("%q: %+v, %v", outcome, r.Rework, err)
		}
	}
}

// Claim after claim, the earlier list keeps the newest items.
func TestClaimHistoryIsBounded(t *testing.T) {
	t.Parallel()
	r := &Record{ID: "r-1"}
	const perRun = 20
	const runs = maxEarlier/perRun + 2
	for n := range runs {
		r.State, r.Recommendations = note.InReview, nil
		for range perRun {
			r.Recommendations = append(r.Recommendations, item(1, n+1))
		}
		if err := r.Claim("go", day); err != nil {
			t.Fatal(err)
		}
	}
	if n := len(r.Earlier); n != maxEarlier || r.Earlier[n-1].Line != runs || r.Earlier[0].Line == 1 {
		t.Errorf("%d items, from run %d to %d", n, r.Earlier[0].Line, r.Earlier[n-1].Line)
	}
}

// A reopen keeps the history with the branches of a PR still open, through the claim after it.
func TestReopenHistory(t *testing.T) {
	t.Parallel()
	for _, open := range []bool{true, false} {
		want := cleared
		if open {
			want = kept
		}
		r := withHistory(note.Done)
		if err := r.Reopen(ByDeveloper, open); err != nil || !want(r) {
			t.Errorf("open=%v: %+v, %v", open, r, err)
		}
		if err := r.Claim("go", day); err != nil || !want(r) {
			t.Errorf("open=%v, claimed: %+v, %v", open, r, err)
		}
	}
	r := withHistory(note.Done)
	r.Branches = nil
	if err := r.Reopen(ByDeveloper, true); err != nil || !cleared(r) {
		t.Errorf("an open pr and no branches: %+v, %v", r, err)
	}
}

// Closing keeps the earlier list only of a published run, as it does the recommendations.
func TestCloseHistory(t *testing.T) {
	t.Parallel()
	for phase, keeps := range map[Phase]bool{PhasePublished: true, PhaseRefused: false} {
		r := withHistory(note.InReview)
		r.Phase = phase
		if err := r.Move(note.Dropped, "no", day); err != nil {
			t.Fatal(err)
		}
		if keeps && (len(r.Earlier) != 1 || len(r.Recommendations) != 2 || r.Rework == nil) || !keeps && !cleared(r) {
			t.Errorf("%s: %+v", phase, r)
		}
	}
}

// An undone claim leaves the record's fields as they were, as the file holds them.
func TestUnclaimRestoresHistory(t *testing.T) {
	t.Parallel()
	s, _ := newStore(t, false)
	seed := withHistory(note.InReview)
	seed.Ref, seed.Report, seed.Phase, seed.Stage = ref(t, "o/r#1"), "beef", PhasePublished, StagePublish
	seed.Blocked = true
	seed.Pane, seed.WS, seed.Model, seed.Harness, seed.Session, seed.Account = "p1", "/ws/1", "m", "h", "s", "a"
	if _, err := s.Create(t.Context(), day, "test", seed); err != nil {
		t.Fatal(err)
	}
	fields := func() Record {
		r, err := s.Get("r-1")
		if err != nil {
			t.Fatal(err)
		}
		c := *r
		c.doc, c.raw = nil, nil // the order of its keys
		return c
	}
	before := fields()
	var prev []*Record
	if _, err := s.Mutate(t.Context(), day, "test", func(tx *Tx) (_ string, err error) {
		prev, err = tx.Claim("r-1", "again", day, func(r *Record) { r.Pane, r.Blocked = "p9", false; r.StartRun() })
		return "claim", err
	}); err != nil {
		t.Fatal(err)
	}
	if c := fields(); !kept(&c) {
		t.Fatalf("claimed: %+v", c)
	}
	if err := s.Unclaim(t.Context(), day, "test", prev); err != nil {
		t.Fatal(err)
	}
	if after := fields(); !reflect.DeepEqual(after, before) {
		t.Errorf("unclaimed:\n%+v\nwant:\n%+v", after, before)
	}
}
