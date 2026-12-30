package run

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"

	"github.com/firefly-engineering/quartermaster/internal/decision"
	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
	"github.com/firefly-engineering/quartermaster/worklog/internal/publish"
	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
)

// The decisions of a run (spec §9.2, ADR 0030): "worth reworking", before its rework, and "nothing
// new", after a review that answers a response. publish.Next says when
// to ask each, only where its default would start another agent, and what follows from the answer: it
// can skip a stage or end the loop and never add to either, and the gates never see one.
//
// A decision is asked once: the attempt is written on the record before the call, and its outcome, no
// answer included, before anything acts on it. So a dispatch or a write that fails, or a cap,
// never has it asked again at each refresh. The model is called under the run lock alone, never inside a mutation of the vault.

// Decisions is what a run may put to a model. The zero value asks nothing.
type Decisions struct {
	Module decision.Module
	// The threshold of each decision; nil does not ask it.
	WorthReworking *float64
	NothingNew     *float64
}

// What of an issue goes into a decision's input, in runes: a model needs the ask, not the whole of
// it, and a huge one would eat the cap. A report's and a review's texts are bounded as they are read.
const (
	maxDecisionTitle = 300
	maxDecisionIssue = 6000
)

// asker asks the decisions of one publishing of rec's run in repo.
type asker struct {
	Deps
	was     *record.Record // rec as read, which the writes check it still is
	rec     *record.Record
	members []*record.Record // a batch's
	repo    string
	ask     Ask
	// outcomes are the record's decisions, with those asked since.
	outcomes []publish.Decision
	warnings *[]string // where to add one
}

// next is what run does next by f and pub, every decision it depends on asked. lessons are its
// report's. conflicts reads f.Conflicts, which next sets, once and only when they matter. An error
// leaves the step that awaits the answer.
func (a *asker) next(ctx context.Context, run publish.Run, f *publish.Facts, pub config.Publish, lessons string,
	conflicts func() ([]publish.Conflict, error)) (publish.Step, error) {
	run.Decided = map[string]string{}
	looked := false
	for {
		step := publish.Next(run, *f, pub)
		if !looked && run.ConflictsMatter(step, *f, pub) {
			looked = true
			var err error
			if f.Conflicts, err = conflicts(); err != nil {
				return step, err
			}
			if len(f.Conflicts) > 0 {
				continue
			}
		}
		var answer string
		var err error
		switch step.Ask {
		case "":
			return step, nil
		case publish.WorthReworking:
			answer, err = a.worthReworking(ctx, len(f.Paths), f.Lines, lessons)
		case publish.NothingNew:
			answer, err = a.nothingNew(ctx, step.Read.Items, step.Read.Round)
		default:
			err = fmt.Errorf("no decision is called %q", step.Ask)
		}
		if err != nil {
			return step, err
		}
		run.Decided[step.Ask] = answer
	}
}

// worthReworking asks whether the first implementation, of the given size and with its report's
// lessons, is worth reworking.
func (a *asker) worthReworking(ctx context.Context, files, lines int, lessons string) (string, error) {
	return a.decide(ctx, 0, a.Decisions.WorthReworking, decision.Decision{
		Name: publish.WorthReworking,
		Question: "The JSON text describes a ticket that an agent has implemented once: the issue, how much its implementation " +
			"changed, and the lessons the agent noted. Is it worth having a second agent implement the ticket again from " +
			"scratch, knowing those lessons?",
		Options: []decision.Option{
			{ID: publish.DecidedYes, Description: "The ticket is large or subtle, or the lessons tell of a wrong turn, a workaround or a better design: a second implementation would likely be clearly better."},
			{ID: publish.DecidedNo, Description: "The ticket is small, mechanical or plainly solved: a second implementation would come out much the same."},
		},
	}, func() (any, error) {
		title, body := a.rec.Title, ""
		if a.rec.Ref != (note.Ref{}) {
			is, err := a.issue(ctx, a.rec.Ref)
			if err != nil {
				return nil, fmt.Errorf("the ticket %s could not be read: %w", a.rec.Ref, err)
			}
			title, body = is.Title, is.Body
		}
		return map[string]any{
			"issue":                map[string]string{"title": clip(title, maxDecisionTitle), "body": clip(body, maxDecisionIssue)},
			"first_implementation": map[string]int{"files_changed": files, "lines_changed": lines},
			"lessons":              lessons,
		}, nil
	})
}

// nothingNew asks whether the review of round, which by the exact comparison asks something new
// (publish.ResponseDue), only repeats in other words what the last response answered.
func (a *asker) nothingNew(ctx context.Context, items []publish.ReviewItem, round int) (string, error) {
	return a.decide(ctx, round, a.Decisions.NothingNew, decision.Decision{
		Name: publish.NothingNew,
		Question: "The JSON text holds the recommendations of two reviews of the same changes: those answered before, and those of " +
			"the review made since. Does every recommendation of this review only repeat one that was answered before?",
		Options: []decision.Option{
			{ID: publish.DecidedYes, Description: "Each recommendation of this review asks for the same thing as one answered before, if in other words or at another line."},
			{ID: publish.DecidedNo, Description: "At least one recommendation of this review asks for something that none answered before did."},
		},
	}, func() (any, error) {
		var now []publish.Recommendation
		for _, i := range items {
			if i.Round == round {
				now = append(now, i.Recommendation)
			}
		}
		return map[string]any{"answered_before": publish.LastAnswered(items, round), "this_review": now}, nil
	})
}

// decide is the answer to dec about round, 0 for none: the one the record has, else the module's,
// which it writes on the record at once. "" is no answer, on which the caller's default applies:
// the decision is not asked, or got none. input, encoded as JSON so that no part of it passes for
// another, is only made for a decision that is asked.
func (a *asker) decide(ctx context.Context, round int, threshold *float64, dec decision.Decision, input func() (any, error)) (string, error) {
	if i := slices.IndexFunc(a.outcomes, publish.Decision{Name: dec.Name, Round: round}.Same); i >= 0 {
		return a.outcomes[i].Answer, nil
	}
	if threshold == nil || a.Decisions.Module.Backend == nil || a.maybePrivate(a.rec, a.members, a.repo) {
		return "", nil
	}
	warn := func(why string) {
		*a.warnings = append(*a.warnings, fmt.Sprintf("%s: %s got no answer, so the code's default applies: %s", a.rec.ID, dec.Name, firstLine(why)))
	}
	of, err := input()
	if err != nil { // nothing was asked
		warn(err.Error())
		return "", nil
	}
	text, err := json.Marshal(of)
	if err != nil {
		return "", err
	}
	// Written first as an attempt that failed: a call is paid for once made, so nothing that stops
	// what follows, a vault that cannot be committed or the caller's end, may have it made again.
	kept := publish.Decision{Name: dec.Name, Round: round, Question: dec.Question,
		Cause: decision.Failed, Reason: "its outcome was not recorded", Backend: a.Decisions.Module.Backend.Name()}
	if err := a.keep(ctx, kept, "asked"); err != nil {
		return "", err
	}
	dec.Threshold = *threshold
	got := a.Decisions.Module.Ask(ctx, dec, string(text))
	if got.Cause == decision.Capped || got.Cause == decision.Failed {
		warn(got.Reason)
	}
	kept.Answer, kept.Probability, kept.Cause, kept.Reason = got.Option, got.Probability, got.Cause, got.Reason
	return got.Option, a.keep(ctx, kept, "decided")
}

// keep writes d on the record, in place of the outcome it has of the same decision; what names the
// write.
func (a *asker) keep(ctx context.Context, d publish.Decision, what string) error {
	set := func(list []publish.Decision) []publish.Decision {
		list = slices.DeleteFunc(slices.Clone(list), d.Same)
		return append(list, d)
	}
	if _, _, err := a.update(ctx, a.was, a.ask, a.was.ID+" "+d.Name+" "+what, func(r *record.Record) error {
		r.Decisions = set(r.Decisions)
		return nil
	}); err != nil {
		return err
	}
	a.outcomes = set(a.outcomes)
	return nil
}

// maybePrivate reports whether text of the run may be a private tracker's (ADR 0017): its work is a
// private task, or a project of it has such a tracker, whose text a worker of the project may have
// put in a report or a reviewer in a recommendation. A Jira ticket's text is as private, and so is
// that of a project whose tickets are Jira's (ADR 0034).
func (d Deps) maybePrivate(rec *record.Record, members []*record.Record, repo string) bool {
	held := func(repo string) bool { return d.Projects.HasPrivate(repo) || d.Projects.Project(repo).Jira != nil }
	of := func(r *record.Record) bool { return r.Ref.Jira() || held(r.Repo) || held(r.Ref.Repo) }
	return private(rec, members) || held(repo) || of(rec) || slices.ContainsFunc(members, of)
}
