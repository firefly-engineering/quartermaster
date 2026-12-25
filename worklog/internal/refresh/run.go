package refresh

import (
	"context"
	"errors"
	"fmt"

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

// Reports are the hashes, by record id, of the reports of recs that refresh would apply: one that
// passes its checks and was not applied already. It reads the records' checkouts, writes nothing
// and takes no lock.
func (r Reconciler) Reports(ctx context.Context, recs []*record.Record) map[string]string {
	out := map[string]string{}
	for _, rec := range recs {
		if l := r.deps().Look(ctx, nil, rec, nil, run.Ask{Probe: true}); l.Report != "" {
			out[rec.ID] = l.Report
		}
	}
	return out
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

// Publish is what a refresh does of rec's run, for `worklog publish` (spec §9.2): a refused run
// is tried again too, and past the deny, size and verdict gates when force is set. The plan holds
// the record's change, and the run lock: the caller applies it and closes it, also on an error,
// which says why nothing was published.
func (r Reconciler) Publish(ctx context.Context, rec *record.Record, members []*record.Record, force bool) (Plan, error) {
	d := r.deps()
	p := Plan{hold: &run.Hold{}}
	recs, followed, warnings := d.RetryFollowups(ctx, p.hold, []*record.Record{rec})
	p.followed, p.warnings = followed, warnings
	l := d.Look(ctx, p.hold, recs[0], members, run.Ask{Publish: true, Force: force})
	p.warnings = append(p.warnings, l.Warnings...)
	if l.Update != nil {
		m := recordMove(l.Record).with(l.Update)
		p.moves = append(p.moves, m)
		p.recordHeld(m, l.Held)
	}
	switch {
	case p.Err() != nil:
		return p, p.Err()
	case l.Unpublished != "":
		return p, errors.New(l.Unpublished)
	case l.Update != nil:
		return p, nil
	case rec.WS == "":
		return p, fmt.Errorf("%s has no checkout", rec.ID)
	}
	return p, fmt.Errorf("%s is not awaiting publication", rec.ID)
}
