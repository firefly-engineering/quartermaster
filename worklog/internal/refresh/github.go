package refresh

import (
	"context"
	"fmt"
	"strings"

	"github.com/firefly-engineering/quartermaster/internal/tracker"
	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
)

// evidence is what the tracker proves about a ref: a state to move to with its summary, or none and
// why.
type evidence struct {
	to      note.State // 0: no move
	summary string
	reason  string
	is      tracker.Issue // what was read, zero when it could not be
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
	if g.Tracker == nil {
		return evidence{reason: "tracker: not available"}
	}
	is, err := g.issue(ctx, ref)
	if err != nil {
		return evidence{reason: err.Error()}
	}
	e := read(ref, is)
	e.is = is
	return e
}

// read is what is, the issue or PR of ref, proves.
func read(ref note.Ref, is tracker.Issue) evidence {
	switch {
	case is.State == tracker.Open:
		return evidence{reason: ref.String() + " is open"}
	case is.PullRequest && is.State == tracker.Merged:
		return evidence{to: note.Done, summary: "merged " + is.URL}
	case is.PullRequest:
		return evidence{reason: ref.String() + " was closed without being merged"}
	}
	if ref.Linear() {
		return linearEvidence(ref, is)
	}
	if ref.Jira() {
		return jiraEvidence(ref, is)
	}
	if ref.Beadwork() {
		return beadworkEvidence(ref, is)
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

// linearEvidence reads a closed Linear issue (ADR 0013): the workflow-state type completed is
// DONE, canceled and duplicate are DROPPED, and each summary names that state.
func linearEvidence(ref note.Ref, is tracker.Issue) evidence {
	switch is.Reason {
	case tracker.Completed:
		return evidence{to: note.Done, summary: "Linear state completed: " + is.URL}
	case tracker.NotPlanned:
		return evidence{to: note.Dropped, summary: "Linear state canceled: " + is.URL}
	case tracker.Duplicate:
		return evidence{to: note.Dropped, summary: "Linear state duplicate: " + is.URL}
	}
	return evidence{reason: fmt.Sprintf("%s is closed as %q on Linear", ref, is.Reason)}
}

// jiraEvidence reads a finished Jira ticket (ADR 0034): DROPPED when it was resolved as not done or
// as a duplicate, else DONE, the summary naming its status.
func jiraEvidence(ref note.Ref, is tracker.Issue) evidence {
	to := note.Done
	if is.Reason == tracker.NotPlanned || is.Reason == tracker.Duplicate {
		to = note.Dropped
	}
	return evidence{to: to, summary: fmt.Sprintf("Jira status %s (%s): %s", is.Status, strings.ReplaceAll(string(is.Reason), "_", " "), ref.URL())}
}

// beadworkEvidence reads a closed private task (ADR 0017): closed, whatever the reason bw
// recorded, is DONE, the summary naming beadwork's state. Dropping a private item is the user's
// call, so no reason is read as DROPPED.
func beadworkEvidence(ref note.Ref, is tracker.Issue) evidence {
	summary := "beadwork state closed"
	if is.Reason != "" {
		summary += " (" + string(is.Reason) + ")"
	}
	return evidence{to: note.Done, summary: summary + ": " + ref.String()}
}
