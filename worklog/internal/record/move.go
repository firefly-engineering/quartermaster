package record

import (
	"errors"
	"fmt"

	"github.com/firefly-engineering/quartermaster/internal/vocab"
	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
)

// ErrClaimed is the error of claiming a record that is claimed already, or finished.
var ErrClaimed = errors.New(vocab.Refused)

// Move moves r, a work item (not a manual action), to state to with summary, as spec §4.3 says:
// a move that closes it sets `closed` to date and takes it out of *Next*; a summary replaces the
// record's (SetSummary), and an empty one keeps it. An `IN_REVIEW` record with no `pr` takes the first pull
// request its summary links (PRIn,
// SummaryPR), so the review action and the dashboard find it. A move to `WAITING` gives the record the
// phase its summary says it waits in (AgentRun.waits).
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
	closes := to == note.Done || to == note.Dropped
	if from == note.Waiting {
		r.waits(r.Summary) // one with no phase stored yet, before it is reworded
	}
	if from != to {
		r.moved(closes)
	}
	if summary != "" {
		r.SetSummary(summary)
	}
	if to == note.Waiting {
		if _, asks := AskedPhase(summary); asks || from == note.Waiting && r.restates(summary) {
			r.restated()
		}
		r.waits(r.Summary)
	}
	if closes {
		if from != to || r.Closed == "" {
			r.Closed = date
		}
		r.Next = 0
		r.closed()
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
// is the caller's to set. The history of the runs before stays (AgentRun.endKeeping), but for a
// claim that starts from nothing (claimKeepsHistory).
func (r *Record) Claim(summary, date string) error {
	if err := r.CheckClaim(); err != nil {
		return err
	}
	if r.claimKeepsHistory() {
		r.endKeeping()
	} else {
		r.endDropping()
	}
	return r.Move(note.InProgress, summary, date)
}

// claimKeepsHistory reports whether a claim of r continues work that has a history, where one of
// a backlog record with nothing pushed starts from nothing.
func (r *Record) claimKeepsHistory() bool { return r.State != note.Todo || len(r.Branches) > 0 }

// KeepsRework reports whether r's rework survives a claim, so that the next run gets no other.
func (r *Record) KeepsRework() bool { return r.claimKeepsHistory() && r.reworkSettled() }

// restore puts back what a claim changed on r, was being r before it. What a claim leaves alone
// stays as it is now.
func (r *Record) restore(was *Record) {
	r.State, r.Summary, r.Links, r.Closed, r.Next = was.State, was.Summary, was.Links, was.Closed, was.Next
	r.OldPanes, r.WaitingSince, r.Changed = was.OldPanes, was.WaitingSince, was.Changed
	r.AgentRun.restore(&was.AgentRun)
}
