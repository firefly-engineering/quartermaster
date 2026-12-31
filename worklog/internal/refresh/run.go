package refresh

import (
	"cmp"
	"context"
	"slices"

	"github.com/firefly-engineering/quartermaster/worklog/internal/dispatch"
	"github.com/firefly-engineering/quartermaster/worklog/internal/engine"
	"github.com/firefly-engineering/quartermaster/worklog/internal/environment"
	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
	"github.com/firefly-engineering/quartermaster/worklog/internal/run"
)

// deps is what the run package gets of the reconciler: what only a run needs (Run) and what both
// use, with each rex's agents read once per refresh.
func (g *gatherer) deps() run.Deps {
	return run.Deps{Settings: g.Run, Tracker: g.Tracker, Rex: g.Rex, Machines: g.Machines, Servers: g.servers,
		Projects: g.Projects, Environment: g.Environment}
}

// settle has rec's run settled, which writes it, and adds what was written to the plan's report.
// It returns the record as it now is, and why the run left it as it was when the caller is to go
// on checking it: settled says it is not. A WAITING run that is left so, whose agent's tab was gone before its
// report was read, has its environment rest.
func (g *gatherer) settle(ctx context.Context, p *Plan, rec *record.Record) (now *record.Record, why string, settled bool) {
	was, gone := rec, g.waitsAlone(ctx, rec)
	res, err := g.deps().Settle(ctx, rec, g.members[rec.ID], run.Ask{})
	if err != nil {
		p.err = err
		return rec, "", true
	}
	if res.Record != nil {
		rec = res.Record
	}
	ref := refOf(rec)
	p.wrote(res)
	if res.Applied != nil {
		p.moves = append(p.moves, move{Applied: Applied{Applied: *res.Applied, Settled: true}, state: rec.State})
	}
	if res.Held != "" {
		p.held = append(p.held, Held{Item: rec.ID, Ref: ref, Reason: res.Held,
			Repo: rec.Repo, Why: rec.HeldReason, Since: rec.HeldSince, Overdue: rec.HoldOverdue})
	}
	if w := res.Waits; w != nil {
		p.waits = append(p.waits, Wait{Item: rec.ID, Ref: ref, Repo: w.Repo, Environment: cmp.Or(w.Environment, rec.Environment), Machine: w.Machine, Reason: w.Error()})
	}
	if res.Settled && res.Why != "" {
		p.skipped = append(p.skipped, Skipped{Item: rec.ID, Ref: ref, Reason: res.Why})
	}
	// A pane written meanwhile is a new agent's, which nobody looked for.
	if gone && !res.Settled && rec.State == note.Waiting && rec.WS == was.WS && rec.Pane == was.Pane && rec.PaneMachine == was.PaneMachine {
		g.rest(ctx, p, rec, res.Read)
	}
	return rec, res.Why, res.Settled
}

// waitsAlone reports whether rec is a WAITING run in a named environment, the only ones that rest, with no
// agent's tab: it records no pane, or one that the rex of its machine no longer lists. One that rex
// could not be asked about is taken to be there.
func (g *gatherer) waitsAlone(ctx context.Context, rec *record.Record) bool {
	if rec.State != note.Waiting || !environment.Named(rec.EnvironmentOf(rec.WS)) {
		return false
	}
	if rec.Pane == "" {
		return true
	}
	gone, _ := g.paneGone(ctx, rec)
	return gone
}

// retryFollowups has the follow-ups recs still owe filed, before any record is checked, and
// returns recs with those records as written.
func (g *gatherer) retryFollowups(ctx context.Context, p *Plan, recs []*record.Record) []*record.Record {
	// Those to leave as they are stay whole, in their places.
	var due []*record.Record
	var at []int
	for i, rec := range recs {
		if !g.leaves(rec) {
			due, at = append(due, rec), append(at, i)
		}
	}
	now, results, err := g.deps().RetryFollowups(ctx, due)
	recs = slices.Clone(recs)
	for i, rec := range now {
		recs[at[i]] = rec
	}
	p.err = err
	for _, res := range results {
		p.wrote(res)
		if res.Applied != nil {
			p.followed = append(p.followed, Applied{Applied: *res.Applied, Settled: true})
		}
		if res.Why != "" {
			p.skipped = append(p.skipped, Skipped{Item: res.Record.ID, Reason: res.Why})
		}
	}
	return recs
}

// wrote adds to p what settling a run wrote and warned of, and where it started an agent.
func (p *Plan) wrote(res run.Result) {
	p.warnings = append(p.warnings, res.Warnings...)
	if res.Applied != nil {
		p.runs = append(p.runs, res.Files)
	}
	if rec := res.Record; res.Started && rec.Environment != "" {
		on := rec.Machine
		if rec.Environment == environment.None { // which says nothing of the machine's playpens
			on = ""
		}
		p.started = append(p.started, Started{Item: rec.ID, Ref: refOf(rec), Repo: dispatch.CheckoutAt(rec.WS).Repo, Environment: rec.Environment, Machine: on})
	}
}

// Written is res, what applying the plan wrote, with what the runs settled while it was gathered
// wrote.
func (p Plan) Written(res engine.FilesResult) engine.FilesResult {
	for _, w := range p.runs {
		if !w.Changed {
			continue
		}
		res.Files = append(res.Files, w.Files...)
		res.Committed = w.Committed && (res.Committed || !res.Changed)
		res.Changed = true
		if res.Skipped == "" {
			res.Skipped = w.Skipped
		}
	}
	return res
}

// refOf is rec's ref as text, "" for none.
func refOf(rec *record.Record) string {
	if rec.Ref == (note.Ref{}) {
		return ""
	}
	return rec.Ref.String()
}

// recordMove is a move of rec that changes nothing yet.
func recordMove(rec *record.Record) move {
	return move{Applied: Applied{Applied: run.Applied{Item: rec.ID, Ref: refOf(rec), From: rec.State.String()}}, from: rec.State, kind: rec.Kind,
		summary: rec.Summary, pane: rec.Pane, paneOn: rec.PaneMachine, ws: rec.WS}
}
