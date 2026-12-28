package run

import (
	"context"
	"fmt"
	"slices"

	"github.com/firefly-engineering/quartermaster/internal/rex"
	"github.com/firefly-engineering/quartermaster/worklog/internal/dispatch"
	"github.com/firefly-engineering/quartermaster/worklog/internal/publish"
	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
)

// StalledPrefix starts the WAITING summary of an IN_PROGRESS item whose fresh worker went idle
// without moving it. attention lists it, as it lists question: and stuck:.
const StalledPrefix = record.StalledPrefix

// ReportRefusedPrefix starts the WAITING summary of a sandboxed run whose worker stopped
// leaving a report that fails a check.
const ReportRefusedPrefix = record.ReportRefusedPrefix

// refusedSummary is that summary, for reason, why the report was refused, and worker, what its
// worker did: idleIn its pane, or the summary of its exit. The reason quotes the report, which
// the worker wrote, so it is cut to plain text as a summary is.
func refusedSummary(reason, worker string) string {
	return StalledPrefix + " " + publish.PlainText(reason) + "; " + worker
}

// idleIn is what a worker idle in pane does.
func idleIn(pane string) string { return "worker idle in pane " + pane }

// stop is a worker that stopped without moving its record: the phase that means, and the
// WAITING summary saying so.
type stop struct {
	phase   record.Phase
	summary string
}

// refusedWorker is what the stopped worker of pane did, as refusedSummary takes it.
func (s stop) refusedWorker(pane string) string {
	if s.phase == record.PhaseExited {
		return s.summary
	}
	return idleIn(pane)
}

// worker asks rex about the pane rec's agent was started in. A pane that is
// gone, or that no agent occupies any more, is a worker that exited; one whose agent is idle or
// done while still bearing the name the dispatch in its workspace gave it is a worker that
// stalled (it stopped without moving its item): both return a stop. A renamed agent is the
// developer's, and a working one is working. Otherwise it returns why the item stays as it is.
//
// A pane on another machine is not looked for here, where rex would say it is gone or has another's:
// until refresh asks that machine's rex (https://github.com/firefly-engineering/quartermaster/issues/728),
// such a worker is not known to have stopped.
func (d Deps) worker(ctx context.Context, rec *record.Record) (stopped stop, reason string) {
	pane, ws := rec.Pane, rec.WS
	if d.PaneAway != nil && d.PaneAway(rec) {
		return stop{}, fmt.Sprintf("its worker is in pane %s on machine %s, which is not asked about it yet", pane, rec.PaneMachine)
	}
	exited := func(why string) stop { return stop{record.PhaseExited, record.ExitedPrefix + " " + why} }
	p, err := d.Rex.PaneGet(ctx, pane)
	switch {
	case rex.Code(err) == rex.PaneNotFound:
		return exited("pane " + pane + " is gone"), ""
	case err != nil:
		return stop{}, "rex: " + err.Error()
	case p.Kind == "":
		return exited("no agent in pane " + pane), ""
	}
	if p.Status == rex.Idle || p.Status == rex.Done {
		agents := d.Agents
		if agents == nil {
			agents = d.Rex.AgentList
		}
		all, err := agents(ctx)
		if err != nil {
			return stop{}, "rex: " + err.Error()
		}
		if i := slices.IndexFunc(all, func(a rex.Agent) bool { return a.Pane == pane }); i >= 0 && dispatch.IsFreshAgent(all[i].Name, ws) {
			return stop{record.PhaseStalled, StalledPrefix + " " + idleIn(pane)}, ""
		}
	}
	return stop{}, fmt.Sprintf("its worker %s in pane %s is %s", p.Kind, pane, p.Status)
}
