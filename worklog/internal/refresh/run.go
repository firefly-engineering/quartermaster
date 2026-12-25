package refresh

import (
	"context"

	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
	"github.com/firefly-engineering/quartermaster/worklog/internal/run"
)

// deps is what the run package gets of the reconciler: what only a run needs (Run) and what both
// use.
func (r Reconciler) deps() run.Deps {
	return run.Deps{Settings: r.Run, Tracker: r.Tracker, Rex: r.Rex, JJ: r.JJ, Git: r.Git, GH: r.GH,
		Projects: r.Projects, SandboxDir: r.SandboxDir}
}

// runs is deps reading rex's agents once per refresh, as the gatherer does.
func (g *gatherer) runs() run.Deps {
	d := g.deps()
	d.Agents = g.agents
	return d
}

// NewReports are the hashes, by record id, of the reports of recs that refresh would apply
// (run.Deps.NewReports).
func (r Reconciler) NewReports(ctx context.Context, recs []*record.Record) map[string]string {
	return r.deps().NewReports(ctx, recs)
}

// recordMove is a move of rec that changes nothing yet.
func recordMove(rec *record.Record) move {
	from := rec.State
	m := move{Applied: Applied{Item: rec.ID, From: from.String()}, from: from, kind: rec.Kind,
		summary: rec.Summary, pane: rec.Pane, ws: rec.WS}
	if rec.Ref != (note.Ref{}) {
		m.Ref = rec.Ref.String()
	}
	return m
}

// with is m making u, a run's update: the move it plans, and what it reports.
func (m move) with(u *run.Update) move {
	m.run, m.followups = u, u.Followups
	m.from, m.state, m.To = u.From, u.To, ""
	if u.To != 0 {
		m.To = u.To.String()
	}
	m.Summary, m.Report, m.Publish = u.Summary, u.Report, u.Publish
	m.Branches, m.Forced = u.Branches, u.Forced
	if u.PR != "" {
		m.PR = u.PR
	}
	return m
}

// PublishOne publishes the run of rec (run.Deps.PublishOne): `worklog publish` (spec §9.2). The
// plan holds the record's change; a failure that is no refusal is an error, and changes nothing
// but what it pushed.
func (r Reconciler) PublishOne(ctx context.Context, rec *record.Record, members []*record.Record, force bool) (Plan, error) {
	u, err := r.deps().PublishOne(ctx, rec, members, force)
	switch {
	case u == nil:
		return Plan{}, err
	case err != nil:
		return Plan{skipped: []Skipped{{Item: rec.ID, Ref: recordMove(rec).Ref, Reason: err.Error()}}}, err
	}
	return Plan{moves: []move{recordMove(rec).with(u)}}, nil
}
