package run

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/firefly-engineering/quartermaster/internal/claim"
	"github.com/firefly-engineering/quartermaster/internal/rex"
	"github.com/firefly-engineering/quartermaster/worklog/internal/dispatch"
)

// StalledPrefix starts the WAITING summary of an IN_PROGRESS item whose fresh worker went idle
// without moving it. attention lists it, as it lists question: and stuck:.
const StalledPrefix = claim.StalledPrefix

// ReportRefusedPrefix starts the WAITING summary of a sandboxed run whose worker went idle
// leaving a report that fails a check. refresh keeps reading that record's report.
const ReportRefusedPrefix = StalledPrefix + " report skipped:"

// RefusedSummary is that summary, for reason, why the report was refused, and the worker's pane.
// The reason quotes the report, which the worker wrote, so it is cut to plain text as a summary
// is.
func RefusedSummary(reason, pane string) string {
	return StalledPrefix + " " + PlainText(reason) + "; worker idle in pane " + pane
}

func hasStalled(waiting string) bool { return strings.HasPrefix(waiting, StalledPrefix) }

// Worker asks rex about the pane a dispatched item's agent was started in. A pane that is
// gone, or that no agent occupies any more, is a worker that exited; one whose agent is idle or
// done while still bearing the name the dispatch in workspace ws gave it is a worker that
// stalled (it stopped without moving its item): both return the WAITING summary. A renamed
// agent is the developer's, and a working one is working. Otherwise it returns why the item
// stays as it is.
func (d Deps) Worker(ctx context.Context, pane, ws string) (waiting, reason string) {
	p, err := d.Rex.PaneGet(ctx, pane)
	switch {
	case rex.Code(err) == rex.PaneNotFound:
		return "worker exited: pane " + pane + " is gone", ""
	case err != nil:
		return "", "rex: " + err.Error()
	case p.Kind == "":
		return "worker exited: no agent in pane " + pane, ""
	}
	if p.Status == rex.Idle || p.Status == rex.Done {
		agents := d.Agents
		if agents == nil {
			agents = d.Rex.AgentList
		}
		all, err := agents(ctx)
		if err != nil {
			return "", "rex: " + err.Error()
		}
		if i := slices.IndexFunc(all, func(a rex.Agent) bool { return a.Pane == pane }); i >= 0 && dispatch.IsFreshAgent(all[i].Name, ws) {
			return StalledPrefix + " worker idle in pane " + pane, ""
		}
	}
	return "", fmt.Sprintf("its worker %s in pane %s is %s", p.Kind, pane, p.Status)
}
