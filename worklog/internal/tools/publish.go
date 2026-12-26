package tools

import (
	"context"
	"errors"

	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
	"github.com/firefly-engineering/quartermaster/worklog/internal/run"
)

// runs is what settling a record's run takes, its writes dated date; a probe needs none.
func (d Deps) runs(date string) run.Deps {
	// A run's reviewer and responder write no record: the run records their panes.
	agents := d.dispatcher()
	return run.Deps{
		Tracker: d.router(), Rex: d.Host.Rex,
		JJ: run.Command("jj", d.Host.JJ), Git: run.Command("git", d.Host.Git), GH: ghRunner(d),
		Projects: d.Config.Projects, SandboxDir: d.Sandbox.Dir,
		Settings: run.Settings{Harnesses: d.Config.Harness, Publish: d.Config.PublishFor, Stages: d.Config.StagesFor,
			OptOutLabel: d.Config.Stages.OptOutLabel, Format: d.Format, Store: d.records(), Date: date,
			PublisherDir: d.PublisherDir, Review: agents.Review, Respond: agents.Stage, Rework: agents.Rework,
			Decisions: run.Decisions{Module: d.Decisions, WorthReworking: d.Config.Decisions.WorthReworking, NothingNew: d.Config.Decisions.NothingNew}},
	}
}

// ghRunner runs gh to publish, and reads refresh's rate-limit budget; nil when gh was not found,
// so a refresh without gh warns of nothing here.
func ghRunner(d Deps) run.Runner {
	if d.Host.GH == nil {
		return nil
	}
	return run.Command("gh", d.Host.GH)
}

// Publish is `worklog publish <id>` (spec §9.2): the publisher on one record whose sandboxed run
// awaits publication or a review, or was refused, past the deny, size and review gates when
// force is set. It returns what was written, or why nothing was published, and either way what the
// run warned of. Not a tool: forcing is the developer's call, never an agent's.
func (d Deps) Publish(ctx context.Context, date, id string, force bool) (run.Applied, []string, error) {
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
	res, err := d.runs(date).Settle(ctx, rec, members, run.Ask{Publish: true, Force: force})
	switch {
	case err != nil:
		return none, res.Warnings, err
	case res.Why != "":
		return none, res.Warnings, errors.New(res.Why)
	case res.Applied == nil:
		return none, res.Warnings, errors.New("nothing was published")
	}
	return *res.Applied, res.Warnings, nil
}
