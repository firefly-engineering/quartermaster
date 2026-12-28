package refresh

import (
	"context"
	"errors"
	"fmt"

	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
	"github.com/firefly-engineering/quartermaster/worklog/internal/run"
)

// CloseRead closes the tabs of the reviewers and responders whose files the runs of s's records,
// those that of takes, went past (record.ReadAgentsPane), and drops the closed panes from the records, in one mutation
// for tool; none, when there is nothing to drop. It runs once the runs are settled, so a tab closes
// only when what its agent wrote is on the record, and a crash between leaves it to the next
// call. It holds the run lock (spec §7), when there is a tab to close, so no other caller settles a
// run whose pane it drops. dispatch.CloseTab's guards hold: a tab they keep is skipped with why, for
// a later call.
func (r Reconciler) CloseRead(ctx context.Context, s *record.Store, date, tool string, of func(*record.Record) bool) (applied []Applied, skipped []Skipped, err error) {
	// A record that does not read is the caller's warning.
	read := func(rec *record.Record) bool { return rec.ReadAgentsPane() && of(rec) }
	recs, _ := s.List(read)
	if len(recs) == 0 {
		return nil, nil, nil
	}
	unlock, err := s.Engine.LockRun(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("the tabs of read reviews and responses are not closed: %w", err)
	}
	defer unlock()
	recs, _ = s.List(read) // another caller may have gone on with a run since
	g := r.gatherer()
	var closed []Applied
	on := map[string]string{} // the machine of each pane closed, by its record
	for _, rec := range recs {
		a := Applied{Applied: run.Applied{Item: rec.ID, Ref: refOf(rec)}, Pane: rec.Pane}
		var reason string
		if a.Tab, _, reason = g.closeTab(ctx, rec); reason != "" {
			skipped = append(skipped, Skipped{Item: a.Item, Ref: a.Ref, Reason: reason})
			continue
		}
		closed, on[rec.ID] = append(closed, a), rec.PaneMachine
	}
	if len(closed) == 0 {
		return nil, skipped, nil
	}
	_, err = s.Mutate(ctx, date, tool, func(tx *record.Tx) (string, error) {
		applied = nil // a retry starts over
		for _, a := range closed {
			rec, err := tx.Get(a.Item)
			if errors.Is(err, record.ErrNotFound) {
				continue
			}
			if err != nil {
				return "", err
			}
			if rec.Pane != a.Pane || rec.PaneMachine != on[a.Item] {
				continue
			}
			rec.Pane = ""
			if err := tx.Update(rec); err != nil {
				return "", err
			}
			a.From, a.To = rec.State.String(), rec.State.String()
			applied = append(applied, a)
		}
		return fmt.Sprintf("%d panes of read reviews and responses closed", len(applied)), nil
	})
	if err != nil {
		return nil, skipped, fmt.Errorf("the tabs of %d read reviews and responses are closed, but their records keep the panes: %w", len(closed), err)
	}
	return applied, skipped, nil
}
