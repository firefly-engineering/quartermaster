package record

import (
	"errors"
	"fmt"
	"slices"

	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
)

// Requester is who asks to reopen a finished record (spec §4.3).
type Requester string

// The requesters of a reopen.
const (
	ByDeveloper Requester = "the developer" // item_upsert's reopen
	ByBosun     Requester = "bosun"         // item_upsert's reopen with unattended
	ByClaim     Requester = "claim"
	ByRefresh   Requester = "refresh"
	ByRituals   Requester = "rituals"
)

// reopens is the table of the moves out of `DONE` and `DROPPED`, back to `TODO` (spec §4.3): for
// each requester, the states and the kinds it may reopen. A manual action is in no row: nothing
// unticks one.
var reopens = map[Requester]struct {
	from  []note.State
	kinds []Kind
}{
	ByDeveloper: {[]note.State{note.Done, note.Dropped}, []Kind{KindIssue, KindBatch, KindDecision, KindTriage, KindRitual, KindEvent, KindSend}},
	ByBosun:     {[]note.State{note.Done}, []Kind{KindIssue, KindTriage}},
	ByClaim:     {[]note.State{note.Done}, []Kind{KindTriage}},
	ByRefresh:   {[]note.State{note.Done}, []Kind{KindTriage}},
	ByRituals:   {[]note.State{note.Done}, []Kind{KindRitual}},
}

// stopped are the phases of a WAITING triage record whose agent is gone, which the developer may
// reopen too.
var stopped = []Phase{PhaseStalled, PhaseExited, PhaseRefusedReport}

// ErrNoReopen is the error of a reopen the table does not allow.
var ErrNoReopen = errors.New("it cannot be reopened")

// CheckReopen reports why by cannot reopen r, nil when it can. Beside the table, the developer
// may also reopen a triage record that is `WAITING` because its agent stalled or exited, to have
// its issue triaged again.
func (r *Record) CheckReopen(by Requester) error {
	kind := r.Kind
	if kind == "" {
		kind = KindIssue
	}
	rule := reopens[by]
	if slices.Contains(rule.from, r.State) && slices.Contains(rule.kinds, kind) && !r.Done {
		return nil
	}
	if by == ByDeveloper && kind == KindTriage && r.State == note.Waiting && slices.Contains(stopped, r.Phase) {
		return nil
	}
	return fmt.Errorf("%s is a %s %s record: %w by %s (the developer may reopen a DONE or DROPPED record, or a triage one WAITING because its agent stalled or exited)",
		r.ID, r.State, kind, ErrNoReopen, by)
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
	r.Report, r.Forced, r.Blocked, r.WaitingSince = "", nil, false, ""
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
