package dispatch

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/firefly-engineering/quartermaster/bosun/internal/breaker"
	"github.com/firefly-engineering/quartermaster/bosun/internal/events"
	"github.com/firefly-engineering/quartermaster/bosun/internal/worklog"
	"github.com/firefly-engineering/quartermaster/internal/claim"
	"github.com/firefly-engineering/quartermaster/internal/tracker"
)

// The triage pass's circuit breaker (docs/bosun.md, "Triage"): an agent that refuses its prompt
// reads as stalled and frees its slot, so the next candidate would go to it. Two triages in a row
// of a project that end stalled with no comment stop the project's triage until the developer
// closes the event it raises.

// triageComments is how many of comments are a triage agent's.
func triageComments(comments []tracker.Comment, trusted func(string) bool) int {
	n := 0
	for _, c := range comments {
		if triageComment(c, trusted) {
			n++
		}
	}
	return n
}

// triageComment reports whether c is a triage agent's: the developer's login, and the disclaimer
// first.
func triageComment(c tracker.Comment, trusted func(string) bool) bool {
	return trusted(c.Author) && strings.HasPrefix(strings.TrimSpace(c.Text), tracker.TriageDisclaimer)
}

// breakerState settles repo's triages that have ended since the last pass, then raises, or lets
// go of, the project's event.
func (r *run) breakerState(ctx context.Context, reader tracker.Triager, repo string, trusted func(string) bool) error {
	p := r.Breaker.Project(repo)
	if p == nil {
		return nil
	}
	if err := r.closedByHand(ctx, repo, p); err != nil {
		return err
	}
	for _, t := range slices.Clone(p.Running) {
		rec, ok, err := r.Notes.Record(ctx, worklog.RecordBy{ID: t.ID})
		if err != nil {
			return err
		}
		if !ok {
			p.Forget(t.ID)
			continue
		}
		// A record that became the issue's work, or went back to TODO, ended some other way.
		if rec.Kind == worklog.KindTriage && rec.State == "IN_PROGRESS" {
			moved, err := r.stalledTriage(ctx, rec, t.Ref.String())
			if err != nil {
				return err
			}
			if !moved {
				continue
			}
			rec.State, rec.Summary = "WAITING", claim.StalledPrefix
			// The pass's own copy too, so that it is not moved again.
			for i, it := range r.byRef[rec.Ref] {
				if it.ID == rec.ID {
					r.byRef[rec.Ref][i].State, r.byRef[rec.Ref][i].Summary = rec.State, rec.Summary
				}
			}
		}
		stalled := rec.Kind == worklog.KindTriage && rec.State == "WAITING" && strings.HasPrefix(rec.Summary, claim.StalledPrefix)
		if stalled {
			comments, err := reader.Comments(ctx, t.Ref)
			if err != nil {
				return err
			}
			stalled = triageComments(comments, trusted) <= t.Comments
		}
		p.End(t.ID, stalled)
		if !stalled {
			r.Events.Clear(events.Stalls, repo)
		}
	}
	if p.Event > 0 || p.Stalls < breaker.Limit {
		return nil
	}
	n, err := events.Occurrence(ctx, r.Notes, r.day, events.Stalls, repo)
	if err != nil {
		return err
	}
	p.Event = n
	r.Events.Raise(events.TriageStopped(repo, breaker.Limit))
	return r.say(fmt.Sprintf("triage: %s: not triaged any more: %d triages in a row ended stalled with no comment", repo, breaker.Limit))
}

// closedByHand reads the event of a project whose triage stopped: the developer closing it lets
// the pass try again, and one the note never took is raised again.
func (r *run) closedByHand(ctx context.Context, repo string, p *breaker.Project) error {
	if p.Event == 0 {
		return nil
	}
	rec, ok, err := r.Notes.Record(ctx, worklog.RecordBy{ID: events.ID(events.Stalls, repo, p.Event)})
	switch {
	case err != nil:
		return err
	case !ok:
		r.Events.Raise(events.TriageStopped(repo, breaker.Limit))
	case rec.State == "DONE" || rec.State == "DROPPED":
		p.Retry()
		return r.say(fmt.Sprintf("triage: %s: its event was closed: trying one triage again", repo))
	}
	return nil
}
