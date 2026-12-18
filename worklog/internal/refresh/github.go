package refresh

import (
	"context"
	"fmt"

	"github.com/firefly-engineering/quartermaster/internal/tracker"
	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
)

// evidence is what the tracker proves about a ref: a state to move to with its summary, or none and
// why.
type evidence struct {
	to      note.State // 0: no move
	summary string
	reason  string
}

// github asks the tracker about ref once per refresh, and reads the answer as evidence (spec §11):
// a merged PR is DONE; an issue closed as completed is DONE, with what closed it; one closed as
// not planned or as a duplicate is DROPPED. Anything else, an open ref, a PR closed unmerged,
// an issue closed with no reason, proves nothing.
func (g *gatherer) github(ctx context.Context, ref note.Ref) evidence {
	if e, ok := g.refs[ref]; ok {
		return e
	}
	e := g.ask(ctx, ref)
	g.refs[ref] = e
	return e
}

func (g *gatherer) ask(ctx context.Context, ref note.Ref) evidence {
	if ref.Linear() {
		return evidence{reason: ref.String() + ": Linear refs are not reconciled yet"}
	}
	if g.Tracker == nil {
		return evidence{reason: "gh: not available"}
	}
	is, err := g.Tracker.Issue(ctx, ref)
	if err != nil {
		return evidence{reason: err.Error()}
	}
	switch {
	case is.State == tracker.Open:
		return evidence{reason: ref.String() + " is open"}
	case is.PullRequest && is.State == tracker.Merged:
		return evidence{to: note.Done, summary: "merged " + is.URL}
	case is.PullRequest:
		return evidence{reason: ref.String() + " was closed without being merged"}
	}
	switch is.Reason {
	case tracker.Completed:
		if is.ClosedBy != "" {
			return evidence{to: note.Done, summary: "closed by " + is.ClosedBy}
		}
		return evidence{to: note.Done, summary: "closed as completed: " + is.URL}
	case tracker.NotPlanned:
		return evidence{to: note.Dropped, summary: "closed as not planned: " + is.URL}
	case tracker.Duplicate:
		return evidence{to: note.Dropped, summary: "closed as a duplicate: " + is.URL}
	case "":
		return evidence{reason: ref.String() + " is closed with no reason recorded"}
	}
	return evidence{reason: fmt.Sprintf("%s is closed as %s", ref, is.Reason)}
}
