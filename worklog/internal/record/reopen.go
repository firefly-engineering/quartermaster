package record

import (
	"cmp"
	"errors"
	"fmt"

	"github.com/firefly-engineering/quartermaster/internal/vocab"
	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
)

// Requester is who asks to reopen a finished record, [vocab]'s, which holds the table of who may
// (spec §4.3).
type Requester = vocab.Requester

// The requesters of a reopen, [vocab]'s.
const (
	ByDeveloper = vocab.ByDeveloper
	ByBosun     = vocab.ByBosun
	ByClaim     = vocab.ByClaim
	ByRefresh   = vocab.ByRefresh
	ByRituals   = vocab.ByRituals
)

// ErrNoReopen is the error of a reopen the table does not allow.
var ErrNoReopen = errors.New("it cannot be reopened")

// CheckReopen reports why by cannot reopen r, nil when it can (vocab.Record.Reopenable).
func (r *Record) CheckReopen(by Requester) error {
	if r.shared().Reopenable(by) {
		return nil
	}
	return fmt.Errorf("%s is a %s %s record: %w by %s (the developer may reopen a DONE or DROPPED record, or a triage one WAITING because its agent stalled or exited)",
		r.ID, r.State, cmp.Or(r.Kind, KindIssue), ErrNoReopen, by)
}

// Reopen moves r back to `TODO`, after CheckReopen, with nothing of its last run but what
// an open pr still shows. Its branches
// and pr stay only when prOpen says that the pr is still open, and with its branches the history
// the PR's body shows (endLoop). A triage record also drops the
// tier, route and prompt, which were its triage's. The follow-ups stay: they are issues, filed
// or still owed, and so does the pane of a triage's agent, in OldPanes. bosun starts the issue on its own, so its reopen also takes it out of its batch.
func (r *Record) Reopen(by Requester, prOpen bool) error {
	if err := r.CheckReopen(by); err != nil {
		return err
	}
	if r.Kind == KindTriage {
		r.Tier, r.Route = "", ""
		if _, err := r.DropPrompt(); err != nil {
			return err
		}
	}
	r.State, r.Summary, r.Links, r.Closed, r.Next = note.Todo, "", nil, "", 0
	r.SetPane("") // before ws is cleared
	r.WS, r.Model, r.Harness, r.Session, r.Account = "", "", "", "", ""
	r.Report, r.Forced, r.Blocked, r.Unattended, r.WaitingSince = "", nil, false, false, ""
	r.Phase, r.Stage, r.Gate, r.ReviewerStopped = "", "", "", ""
	r.LeftTriage, r.Acked = false, false
	if by == ByBosun {
		r.Batch = ""
	}
	if !prOpen {
		r.PR, r.Branches = "", nil
	}
	r.endLoop(len(r.Branches) > 0)
	return nil
}

// Tick ticks the manual action r: `DONE`, closed on date and out of *Next* (spec §4.4).
func (r *Record) Tick(date string) {
	r.Done, r.State = true, note.Done
	r.Closed, r.Next = date, 0
}
