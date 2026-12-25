package record

import (
	"errors"
	"fmt"

	"github.com/firefly-engineering/quartermaster/internal/claim"
	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
)

// ErrClaimed is the error of claiming a record that is claimed already, or finished.
var ErrClaimed = errors.New(claim.Refused)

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
	if from == note.Waiting && to != note.Waiting && r.Publish == PublishRefused {
		r.Publish = "" // no longer refused: something else is being done about it
	}
	if summary != "" {
		r.SetSummary(summary)
	}
	if to == note.Done || to == note.Dropped {
		if from != to || r.Closed == "" {
			r.Closed = date
		}
		r.Next = 0
		r.Forced = nil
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
// is the caller's to set.
func (r *Record) Claim(summary, date string) error {
	if err := r.CheckClaim(); err != nil {
		return err
	}
	r.Publish = "" // a new run: what an earlier one left awaiting publication is its own
	r.Report = ""  // a new run: any report in the checkout is this run's
	return r.Move(note.InProgress, summary, date)
}
