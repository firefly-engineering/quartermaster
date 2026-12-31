package tools

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/firefly-engineering/quartermaster/worklog/internal/dispatch"
	"github.com/firefly-engineering/quartermaster/worklog/internal/hosttools"
	"github.com/firefly-engineering/quartermaster/worklog/internal/machine"
	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
	"github.com/firefly-engineering/quartermaster/worklog/internal/run"
	"github.com/firefly-engineering/quartermaster/worklog/internal/send"
)

// runs is what settling a record's run takes, its writes dated date; a probe needs none.
func (d Deps) runs(date string) run.Deps {
	// A run's reviewer and responder write no record: the run records their panes.
	agents := d.dispatcher()
	return run.Deps{
		Tracker: d.router(), Rex: d.Host.Rex, Machines: machine.Rexes(d.Machines),
		Projects: d.Config.Projects, Environment: d.Environment,
		Settings: run.Settings{Programs: func(repo string) run.Programs { return programs(d.Host.For(repo)) }, Published: d.published, Away: d.away, PaneAway: d.paneAway, Publish: d.Config.PublishFor, Stages: d.Config.StagesFor,
			OptOutLabel: d.Config.Stages.OptOutLabel, Format: d.Format, Store: d.records(), Date: date, HeldAfter: time.Duration(d.Config.Refresh.HeldAfter),
			PublisherDir: d.PublisherDir, Review: agents.Review, Respond: agents.Stage, Rework: agents.Rework, SendBack: agents.SendBackConflict,
			Decisions: run.Decisions{Module: d.Decisions, WorthReworking: d.Config.Decisions.WorthReworking, NothingNew: d.Config.Decisions.NothingNew}},
	}
}

// published, away and paneAway are dispatch's, by the configuration.
func (d Deps) published(r *record.Record) bool       { return dispatch.Published(d.Config, r) }
func (d Deps) away(r *record.Record, ws string) bool { return dispatch.Away(d.Config, r, ws) }
func (d Deps) paneAway(r *record.Record) bool        { return dispatch.PaneAway(d.Config, r) }

// programs runs h's programs, their errors naming the identity they run under. gh publishes, reads
// the pull requests of a Jira run's branches under the project's identity, and reads refresh's
// rate-limit budget; it is nil when it was not found, so a refresh without gh warns of nothing here.
func programs(h hosttools.Tools) run.Programs {
	p := run.Programs{JJ: run.Command(h.Identity.Called("jj"), h.JJ), Git: run.Command(h.Identity.Called("git"), h.Git)}
	if h.GH != nil {
		p.GH = run.Command(h.Identity.Called("gh"), h.GH)
	}
	return p
}

// Publish is `worklog publish <id>` (spec §9.2): the publisher on one record whose sandboxed run
// awaits publication or a review, or was refused, past the deny, size and review gates when
// force is set. It returns what was written, or why nothing was published, and either way what the
// run warned of. Once written, the tab of a reviewer it read is closed, as refresh closes it. Not
// a tool: forcing is the developer's call, never an agent's.
func (d Deps) Publish(ctx context.Context, date, id string, force bool) (run.Applied, []string, error) {
	return d.publish(ctx, date, id, run.Ask{Publish: true, Force: force})
}

// RefusedDiff is what the refused run of r changed in the files it was refused for, as lines for a
// terminal (run.Deps.RefusedDiff). It writes nothing of the vault or the project.
func (d Deps) RefusedDiff(ctx context.Context, r *record.Record) ([]string, error) {
	return d.runs("").RefusedDiff(ctx, r)
}

func (d Deps) publish(ctx context.Context, date, id string, ask run.Ask) (run.Applied, []string, error) {
	var none run.Applied
	if _, err := d.vault(); err != nil {
		return none, nil, err
	}
	date, err := d.dayOf(date)
	if err != nil {
		return none, nil, err
	}
	s := d.records()
	rec, err := s.Get(id)
	if err != nil {
		return none, nil, err
	}
	var members []*record.Record
	if rec.Kind == record.KindBatch {
		if members, err = s.List(record.InBatch(rec.ID)); err != nil {
			return none, nil, err
		}
	}
	res, err := d.runs(date).Settle(ctx, rec, members, ask)
	switch {
	case err != nil:
		return none, res.Warnings, err
	case res.Why != "":
		return none, res.Warnings, errors.New(res.Why)
	case res.Applied == nil:
		return none, res.Warnings, errors.New("nothing was published")
	}
	// The publish is done whatever becomes of the tab: a refresh closes one left open.
	_, _, _ = d.reconciler(date).CloseRead(ctx, s, date, "publish", func(r *record.Record) bool { return r.ID == id })
	return *res.Applied, res.Warnings, nil
}

// reviewed is the runs a review reads and publishes (review.Runs).
type reviewed struct{ d Deps }

func (v reviewed) ReviewCopy(ctx context.Context, r *record.Record) (run.ReviewCopy, error) {
	return v.d.runs("").ReviewCopy(ctx, r)
}

// PublishReviewed is Publish, forced for the changes that were reviewed and past the gates that were
// confirmed alone: the gates judge anything else anew.
func (v reviewed) PublishReviewed(ctx context.Context, date string, r *record.Record, past []string) (run.Applied, []string, error) {
	return v.d.publish(ctx, date, r.ID, run.Ask{Publish: true, Force: true, Head: r.Refusal.Head, Past: past})
}

// Choose makes choice c of the stopped run of record id, which its link on the dashboard names
// (spec §9.1), and says what it did. Like a send, it checks vault, date and id, since any web page
// can open the link's URI: a run is sent back only while it is stopped. A review is no choice made
// here: the record's ▶ opens it (Click).
func (d Deps) Choose(ctx context.Context, vault, date, id string, c record.Choice) (string, error) {
	own, err := d.vault()
	switch {
	case err != nil:
		return "", err
	case !send.SameDir(vault, own):
		return "", fmt.Errorf("vault %s is not the configured one, vault.repo and vault.dir", vault)
	}
	if date, err = d.dayOf(date); err != nil {
		return "", err
	}
	if err := record.CheckID(id); err != nil {
		return "", fmt.Errorf("not a record id: %q", id)
	}
	switch c {
	case record.ChoiceSendBack:
		res, err := d.dispatcher().SendBack(ctx, date, id)
		if err != nil {
			return "", err
		}
		out := fmt.Sprintf("sent %s back to a new agent in %s (%s)", id, res.To, res.Pane)
		for _, w := range res.Warnings {
			out += "\nwarning: " + w
		}
		return out, nil
	}
	return "", fmt.Errorf("%q is no choice of a stopped run", c)
}
