package record

import (
	"context"
	"fmt"

	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
)

// InBatch picks the members of the batch id: the records whose `batch` names it (ADR 0023).
func InBatch(id string) Filter { return func(r *Record) bool { return r.Batch == id } }

// CheckClaim reports why r cannot be dispatched, nil when it can: Record.CheckClaim for r, and
// for a batch CheckMember for each of its members.
func (s *Store) CheckClaim(r *Record) error {
	_, err := claimMembers(r, s.List)
	return err
}

// Claim moves the record id to `IN_PROGRESS` with summary, as Record.Claim does, and lets mark
// set its dispatch marker. A batch's members move with it, in the same mutation; a member that
// another worker has refuses the whole claim, so nothing is written. A member gets no marker:
// its worker is the batch's. It returns every record it moved as it was, for Store.Unclaim.
func (tx *Tx) Claim(id, summary, date string, mark func(*Record)) ([]*Record, error) {
	r, err := tx.Get(id)
	if err != nil {
		return nil, err
	}
	members, err := claimMembers(r, tx.List)
	if err != nil {
		return nil, err
	}
	prev := []*Record{r.Clone()}
	if err := r.Claim(summary, date); err != nil {
		return nil, err
	}
	mark(r)
	if err := tx.Update(r); err != nil {
		return nil, err
	}
	for _, m := range members {
		if m.State == note.InProgress || !m.Open() {
			continue // a batch dispatched again: the member is its already, or finished
		}
		prev = append(prev, m.Clone())
		if err := m.Claim("dispatched in batch "+id, date); err != nil {
			return nil, err
		}
		m.SetPane("") // a session's, from an earlier send: the member's worker is the batch's
		if err := tx.Update(m); err != nil {
			return nil, err
		}
	}
	return prev, nil
}

// Unclaim puts back what Tx.Claim changed on the records prev, in one mutation, after a claim
// whose prompt was not typed.
func (s *Store) Unclaim(ctx context.Context, date, tool string, prev []*Record) error {
	_, err := s.Mutate(ctx, date, tool, func(tx *Tx) (string, error) {
		for _, p := range prev {
			r, err := tx.Get(p.ID)
			if err != nil {
				return "", err
			}
			r.Links, r.OldPanes, r.Blocked, r.Unattended = p.Links, p.OldPanes, p.Blocked, p.Unattended
			r.State, r.Summary, r.Closed, r.Next, r.Pane, r.WS = p.State, p.Summary, p.Closed, p.Next, p.Pane, p.WS
			r.Model, r.Harness, r.Session, r.Account = p.Model, p.Harness, p.Session, p.Account
			r.Report, r.WaitingSince, r.SpareWS = p.Report, p.WaitingSince, p.SpareWS
			r.Phase, r.Stage, r.Gate, r.ReviewerStopped = p.Phase, p.Stage, p.Gate, p.ReviewerStopped
			r.ReviewRound, r.Recommendations, r.Earlier, r.Rework, r.Decisions = p.ReviewRound, p.Recommendations, p.Earlier, p.Rework, p.Decisions
			r.Changed = p.Changed
			if err := tx.putUnstamped(r); err != nil {
				return "", err
			}
		}
		return "unclaim " + prev[0].ID, nil
	})
	return err
}

// claimMembers is r's members, none unless it is a batch, once r and each of them can be claimed.
// A record list cannot read fails it, naming the file: it may be a member.
func claimMembers(r *Record, list func(Filter) ([]*Record, error)) ([]*Record, error) {
	if err := r.CheckClaim(); err != nil || r.Kind != KindBatch {
		return nil, err
	}
	members, err := list(InBatch(r.ID))
	if err != nil {
		return nil, fmt.Errorf("the members of %s: %w", r.ID, err)
	}
	for _, m := range members {
		if err := r.CheckMember(m); err != nil {
			return nil, err
		}
	}
	return members, nil
}

// CheckMember reports why the batch r cannot take the work of its member m, nil when it can. A
// batch not dispatched yet, `TODO`, takes only `TODO` members: any other state claims the issue
// (ADR 0021). One dispatched again, as after an escalation, has its members already, whatever
// state its last worker left them in, but for one that was given a worker of its own since. The
// error wraps ErrClaimed and names the member.
func (r *Record) CheckMember(m *Record) error {
	switch {
	case r.State != note.Todo && !m.Open():
		return nil // finished in an earlier dispatch
	case m.WS != "":
		return fmt.Errorf("%s, a member of %s, has a fresh dispatch's checkout of its own at %s: %w", m.ID, r.ID, m.WS, ErrClaimed)
	case r.State == note.Todo && m.Claimed(), m.State == note.InProgress && m.Pane != "":
		return fmt.Errorf("%s, a member of %s, is %s: %w", m.ID, r.ID, m.State, ErrClaimed)
	}
	return nil
}
