package refresh

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"

	"github.com/firefly-engineering/quartermaster/internal/tracker"
	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
	"github.com/firefly-engineering/quartermaster/worklog/internal/publish"
	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
	"github.com/firefly-engineering/quartermaster/worklog/internal/run"
)

// A Jira ticket follows its work (ADR 0034). GitHub closes an issue when its pull request merges, and
// Linear's integration moves its own; nothing does so for a ticket, so refresh moves it to the status its
// project's config names for the point its record has reached: in progress, in review, done. Each
// point is answered once, and noted on the record, so a person who moves the ticket elsewhere is not
// undone; a ticket is never moved back.

// ticketOp notes on record id that the ticket reached point, and was moved to status: "" when it was
// there already, or could not go. left is why the ticket of finished work stays open, "" when it does not:
// it goes in the record's summary, as a warning is easily missed and bosun holds what the ticket blocks.
type ticketOp struct {
	id     string
	ref    tracker.Ref
	point  record.Point
	status string
	left   string
}

// statusOf is the status j names for point, "" for none.
func statusOf(j config.JiraProject, point record.Point) string {
	switch point {
	case record.PointInProgress:
		return j.InProgress
	case record.PointInReview:
		return j.InReview
	}
	return j.Done
}

// worked is the record that holds the work of rec: a member's batch, which has the agent and the pull
// requests, else rec.
func (g *gatherer) worked(rec *record.Record) *record.Record {
	if b := g.records[rec.Batch]; b != nil && rec.PR == "" {
		return b
	}
	return rec
}

// ticket moves the ticket of rec, an open record, to where its work is, and returns what the ticket
// proves of the record: e, what it was read as, or DONE when it is open and its work has merged. A
// ref of another tracker, and a ticket that could not be read, stay as they are.
func (g *gatherer) ticket(ctx context.Context, p *Plan, rec *record.Record, e evidence) evidence {
	if !rec.Ref.Jira() || rec.Kind != record.KindIssue && rec.Kind != "" || e.is.State == 0 {
		return e
	}
	if e.is.State != tracker.Open {
		p.tickets = append(p.tickets, ticketOp{id: rec.ID, ref: rec.Ref, point: record.PointDone}) // finished: nothing is left to move
		return e
	}
	work := g.worked(rec)
	merged, reason, _ := g.merged(ctx, rec, work)
	if merged != "" {
		g.moveTicket(ctx, p, rec, e.is, record.PointDone)
		return evidence{to: note.Done, summary: "merged " + merged, is: e.is}
	}
	if reason != "" {
		e.reason += "; " + reason
	}
	switch work.State {
	case note.InProgress:
		g.moveTicket(ctx, p, rec, e.is, record.PointInProgress)
	case note.InReview:
		g.moveTicket(ctx, p, rec, e.is, record.PointInReview)
	}
	return e
}

// lateTicket moves the ticket of rec, a DONE record, to done when its work merged and refresh has not
// answered that yet: bosun or the developer finished the record, or Jira failed when refresh did. Work that
// will never finish the ticket is an answer too, with a warning when the ticket is open, so that its
// pull requests are not read at every refresh for good.
func (g *gatherer) lateTicket(ctx context.Context, p *Plan, rec *record.Record) {
	if !rec.Ref.Jira() || rec.Kind != record.KindIssue && rec.Kind != "" || rec.TicketPoint == record.PointDone || g.Projects.CheckRepo(rec.Ref, rec.Repo) != nil {
		return
	}
	work := g.worked(rec)
	merged, reason, final := g.merged(ctx, rec, work)
	if merged == "" && (!final || work.Open()) { // an open batch may have another pull request yet
		return
	}
	e := g.github(ctx, rec.Ref)
	if merged == "" && e.is.State == tracker.Open {
		p.warnings = append(p.warnings, fmt.Sprintf("%s: %s is DONE but its ticket is open, and is left so: %s", rec.Ref, rec.ID, reason))
		p.tickets = append(p.tickets, ticketOp{id: rec.ID, ref: rec.Ref, point: record.PointDone, left: "its pull requests do not finish it"})
		return
	}
	switch e.is.State {
	case 0:
		p.warnings = append(p.warnings, fmt.Sprintf("%s: %s is DONE but its ticket could not be read: %s", rec.Ref, rec.ID, e.reason))
	case tracker.Open:
		g.moveTicket(ctx, p, rec, e.is, record.PointDone)
	default:
		p.tickets = append(p.tickets, ticketOp{id: rec.ID, ref: rec.Ref, point: record.PointDone})
	}
}

// merged is the URL of the pull request of work once it has merged, with every other one of its
// branches: a stack merges as one, and a ticket is not done while a part of its work is in review.
// Else it is "", and reason says what could not be read or is still open, or, when final, why these pull
// requests never will finish the ticket: one of them has to close it, by a closing keyword, as on GitHub. A
// first part, or a batch, may leave it undone.
func (g *gatherer) merged(ctx context.Context, rec, work *record.Record) (prURL, reason string, final bool) {
	pr := work.PR
	if pr == "" && work.State == note.InReview {
		pr = work.SummaryPR()
	}
	if pr == "" {
		return "", "", false
	}
	ref, ok := tracker.RefFromURL(pr)
	if !ok {
		var err error
		if ref, err = tracker.ParseRef(pr, work.Repo); err != nil {
			return "", "", false
		}
	}
	e := g.github(ctx, ref)
	switch {
	case e.is.State == 0 || e.is.State == tracker.Open:
		return "", e.reason, false
	case !e.is.PullRequest:
		return "", ref.String() + " is no pull request", true
	case e.is.State != tracker.Merged:
		return "", e.is.URL + " was closed and not merged", true
	}
	named := publish.Closes(e.is.Body, rec.Ref)
	undone := fmt.Sprintf("%s merged, and closes no %s", e.is.URL, rec.Ref)
	if len(work.Branches) < 2 {
		if !named {
			return "", undone, true
		}
		return e.is.URL, "", false
	}
	gh := g.Run.ProgramsFor(ref.Repo).GH
	if gh == nil {
		return "", "the pull requests of the other branches could not be read: gh is not available", false
	}
	owner, _, _ := strings.Cut(ref.Repo, "/")
	for _, b := range work.Branches {
		out, err := gh(ctx, "api", "repos/"+ref.Repo+"/pulls?state=all&head="+url.QueryEscape(owner+":"+b))
		if err != nil {
			return "", fmt.Sprintf("the pull request of %s could not be read: %v", b, err), false
		}
		var prs []struct {
			URL    string `json:"html_url"`
			State  string `json:"state"`
			Merged string `json:"merged_at"`
			Body   string `json:"body"`
		}
		if err := json.Unmarshal(out, &prs); err != nil {
			return "", fmt.Sprintf("the pull request of %s could not be read: %v", b, err), false
		}
		for _, o := range prs {
			if o.State == "open" {
				return "", o.URL + " is still open", false
			}
			named = named || o.Merged != "" && publish.Closes(o.Body, rec.Ref)
		}
	}
	if !named {
		return "", undone, true
	}
	return e.is.URL, "", false
}

// moveTicket moves is, the open ticket of rec, to the status its project names for point, unless rec
// has that point or a later one already, or none is named. A ticket that is at that status, or at a
// later point's, stays there. With no status named for done, that the ticket stays open is a warning, said
// once: bosun holds back what it blocks. A status its workflow does not allow is a warning, said once; any other
// failure is one that the next refresh tries again.
func (g *gatherer) moveTicket(ctx context.Context, p *Plan, rec *record.Record, is tracker.Issue, point record.Point) {
	if g.Projects.CheckRepo(rec.Ref, rec.Repo) != nil {
		return // a record of another project's: not ours to move
	}
	j := *g.Projects.Project(rec.Repo).Jira
	points := record.Points()
	at := slices.Index(points, point)
	to := statusOf(j, point)
	if slices.Index(points, rec.TicketPoint) >= at {
		return
	}
	op := ticketOp{id: rec.ID, ref: rec.Ref, point: point}
	if to == "" {
		if point == record.PointDone {
			p.warnings = append(p.warnings, fmt.Sprintf("%s: the work of %s merged, but its ticket stays open on Jira, and holds back the tickets it blocks, until you close it there: "+
				"projects.%q.jira names no done status", rec.Ref, rec.ID, rec.Repo))
			op.left = "its project names no done status"
			p.tickets = append(p.tickets, op)
		}
		return
	}
	if slices.ContainsFunc(points[at:], func(q record.Point) bool { return strings.EqualFold(statusOf(j, q), is.Status) }) {
		p.tickets = append(p.tickets, op)
		return
	}
	mover, ok := g.Tracker.(tracker.StatusMover)
	if !ok {
		return
	}
	err := mover.MoveTo(ctx, rec.Ref, to)
	if err != nil {
		p.warnings = append(p.warnings, fmt.Sprintf("%s: %s could not be moved from %q to %q: %v", rec.ID, rec.Ref, is.Status, to, err))
		if !errors.Is(err, tracker.ErrTransition) {
			return
		}
		if point == record.PointDone {
			op.left = fmt.Sprintf("Jira allows no move from %q to %q", is.Status, to)
		}
	} else {
		op.status = to
	}
	p.tickets = append(p.tickets, op)
}

// applyTickets notes on each ticket's record the point it reached, unless the record went or is
// another ticket's now, and returns the tickets that moved. A ticket left open is noted on a DONE record
// alone: one that did not get there is asked about again, and its move would replace the summary.
func (p Plan) applyTickets(tx *record.Tx) (applied []Applied, err error) {
	for _, o := range p.tickets {
		r, err := tx.Get(o.id)
		if err != nil && !errors.Is(err, record.ErrNotFound) {
			return applied, err
		}
		if err == nil && r.Ref == o.ref && r.TicketPoint != o.point && (o.left == "" || r.State == note.Done) {
			r.TicketPoint = o.point
			if o.left != "" {
				// Not SetSummary, which would drop the links of the summary it adds to.
				r.Summary = strings.TrimPrefix(r.Summary+"; ticket left open: "+o.left, "; ")
			}
			if err := tx.Update(r); err != nil {
				return applied, err
			}
		}
		if o.status != "" {
			state := ""
			if err == nil {
				state = r.State.String()
			}
			applied = append(applied, Applied{Applied: run.Applied{Item: o.id, Ref: o.ref.String(), From: state, To: state}, Ticket: o.status})
		}
	}
	return applied, nil
}
