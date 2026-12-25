package run

import (
	"context"
	"fmt"
	"slices"

	"github.com/firefly-engineering/quartermaster/internal/rex"
	"github.com/firefly-engineering/quartermaster/worklog/internal/dispatch"
	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
	"github.com/firefly-engineering/quartermaster/worklog/internal/publish"
	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
)

// StalledPrefix starts the WAITING summary of an IN_PROGRESS item whose fresh worker went idle
// without moving it. attention lists it, as it lists question: and stuck:.
const StalledPrefix = record.StalledPrefix

// ReportRefusedPrefix starts the WAITING summary of a sandboxed run whose worker stopped
// leaving a report that fails a check.
const ReportRefusedPrefix = record.ReportRefusedPrefix

// RefusedSummary is that summary, for reason, why the report was refused, and worker, what its
// worker did: idleIn its pane, or the summary of its exit. The reason quotes the report, which
// the worker wrote, so it is cut to plain text as a summary is.
func RefusedSummary(reason, worker string) string {
	return StalledPrefix + " " + publish.PlainText(reason) + "; " + worker
}

// idleIn is what a worker idle in pane does.
func idleIn(pane string) string { return "worker idle in pane " + pane }

// Stopped is a worker that stopped without moving its record: the phase that means, and the
// WAITING summary saying so.
type Stopped struct {
	Phase   record.Phase
	Summary string
}

// refusedWorker is what the stopped worker of pane did, as RefusedSummary takes it.
func (s Stopped) refusedWorker(pane string) string {
	if s.Phase == record.PhaseExited {
		return s.Summary
	}
	return idleIn(pane)
}

// StoppedUpdate is the move to WAITING of rec, in progress, whose worker stopped. A worker that
// left a refused report is not silent: refused says why, "" for none.
func StoppedUpdate(rec *record.Record, s Stopped, refused string) *Update {
	if refused != "" {
		s = Stopped{record.PhaseRefusedReport, RefusedSummary(refused, s.refusedWorker(rec.Pane))}
	}
	u := newUpdate(rec).transition(note.Waiting, s.Summary)
	u.phase = s.Phase
	return &u
}

// Worker asks rex about the pane a dispatched item's agent was started in. A pane that is
// gone, or that no agent occupies any more, is a worker that exited; one whose agent is idle or
// done while still bearing the name the dispatch in workspace ws gave it is a worker that
// stalled (it stopped without moving its item): both return a Stopped. A renamed agent is the
// developer's, and a working one is working. Otherwise it returns why the item stays as it is.
func (d Deps) Worker(ctx context.Context, pane, ws string) (stopped Stopped, reason string) {
	exited := func(why string) Stopped { return Stopped{record.PhaseExited, record.ExitedPrefix + " " + why} }
	p, err := d.Rex.PaneGet(ctx, pane)
	switch {
	case rex.Code(err) == rex.PaneNotFound:
		return exited("pane " + pane + " is gone"), ""
	case err != nil:
		return Stopped{}, "rex: " + err.Error()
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
			return Stopped{}, "rex: " + err.Error()
		}
		if i := slices.IndexFunc(all, func(a rex.Agent) bool { return a.Pane == pane }); i >= 0 && dispatch.IsFreshAgent(all[i].Name, ws) {
			return Stopped{record.PhaseStalled, StalledPrefix + " " + idleIn(pane)}, ""
		}
	}
	return Stopped{}, fmt.Sprintf("its worker %s in pane %s is %s", p.Kind, pane, p.Status)
}
