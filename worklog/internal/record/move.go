package record

import (
	"errors"
	"fmt"
	"slices"

	"github.com/firefly-engineering/quartermaster/internal/vocab"
	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
)

// ErrClaimed is the error of claiming a record that is claimed already, or finished.
var ErrClaimed = errors.New(vocab.Refused)

// Move moves r, a work item (not a manual action), to state to with summary, as spec §4.3 says:
// a move that closes it sets `closed` to date and takes it out of *Next*; a summary replaces the
// record's (SetSummary), and an empty one keeps it. An `IN_REVIEW` record with no `pr` takes the first pull
// request its summary links (PRIn,
// SummaryPR), so the review action and the dashboard find it.
func (r *Record) Move(to note.State, summary, date string) error {
	from := r.State
	if err := note.Transition(from, to, summary); err != nil {
		return err
	}
	r.State = to
	if to == note.InReview && r.PR == "" {
		// Before the split, which keeps the pr out of the links.
		if r.PR = PRIn(summary); r.PR == "" {
			r.PR = r.SummaryPR()
		}
	}
	// A change of state ends what the phase said, but a wait on the publisher, and that a
	// finished record's run was published.
	if from != to && !r.AwaitsPublisher() && (r.Phase != PhasePublished || to != note.Done && to != note.Dropped) {
		r.Phase = ""
	}
	if summary != "" {
		r.SetSummary(summary)
	}
	// A restate that gives another reason ends the phase, for the next write to read it
	// (settle). A refused publish stays one, to be tried again.
	if from == note.Waiting && to == note.Waiting && r.Phase != PhaseRefused && r.restates(summary) {
		r.Phase = ""
	}
	if to == note.Done || to == note.Dropped {
		if from != to || r.Closed == "" {
			r.Closed = date
		}
		r.Next = 0
		r.Forced = nil
		if r.Phase != PhasePublished { // a published run keeps them, as it keeps its phase
			r.Stage = ""
			r.endLoop(false)
		}
	}
	return nil
}

// CheckClaim reports why r cannot be dispatched, nil when it can: a `TODO` record is the
// backlog, and a `WAITING` or `IN_REVIEW` one is dispatched again on purpose, as after an
// escalation or bosun's unblock (spec §9.2), its worker having stopped. Any other state is a
// claim, or a finish: the error wraps ErrClaimed and names the state.
func (r *Record) CheckClaim() error {
	switch r.State {
	case note.Todo, note.Waiting, note.InReview:
		return nil
	}
	return fmt.Errorf("%s is %s: %w", r.ID, r.State, ErrClaimed)
}

// Claim moves r to `IN_PROGRESS` with summary (ADR 0021), after CheckClaim. The dispatch marker
// is the caller's to set. The history of the runs before stays (endLoop), but for a claim that
// starts from nothing (claimKeepsHistory).
func (r *Record) Claim(summary, date string) error {
	if err := r.CheckClaim(); err != nil {
		return err
	}
	r.Phase = "" // a new run: what an earlier one left is its own
	r.Stage = ""
	r.endLoop(r.claimKeepsHistory())
	r.Report = "" // a new run: any report in the checkout is this run's
	r.Blocked, r.Unattended = false, false
	return r.Move(note.InProgress, summary, date)
}

// maxEarlier is the recommendations of earlier runs a record keeps: the newest.
const maxEarlier = 100

// endLoop ends r's loop of review and respond, for the next run to start its own from nothing.
// With keep, what the PR's body says of the run stays: its recommendations move to Earlier, and
// a rework that has an outcome stays. Without, all of it goes. The decisions are the run's own and
// go either way: the next run asks anew (ADR 0030).
func (r *Record) endLoop(keep bool) {
	earlier := slices.Concat(r.Earlier, r.Recommendations)
	r.ReviewRound, r.Recommendations, r.Earlier, r.Decisions = 0, nil, nil, nil
	if keep {
		r.Earlier = earlier[max(0, len(earlier)-maxEarlier):]
	}
	if !keep || !r.reworkSettled() {
		r.Rework = nil
	}
}

// claimKeepsHistory reports whether a claim of r continues work that has a history, where one of
// a backlog record with nothing pushed starts from nothing.
func (r *Record) claimKeepsHistory() bool { return r.State != note.Todo || len(r.Branches) > 0 }

func (r *Record) reworkSettled() bool { return r.Rework != nil && r.Rework.Outcome != "" }

// KeepsRework reports whether r's rework survives a claim, so that the next run gets no other.
func (r *Record) KeepsRework() bool { return r.claimKeepsHistory() && r.reworkSettled() }

// StartRun marks r, just claimed for a dispatch, as having a run at work, at its first stage. It
// is the one phase and stage set outside package run, which imports the dispatch and cannot be
// imported by it.
func (r *Record) StartRun() { r.Phase, r.Stage = PhaseWorking, StageImplement }
