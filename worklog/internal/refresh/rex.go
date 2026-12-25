package refresh

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/firefly-engineering/quartermaster/internal/rex"
	"github.com/firefly-engineering/quartermaster/internal/tracker"
	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/dispatch"
	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
	"github.com/firefly-engineering/quartermaster/worklog/internal/send"
)

// paneGone reports whether pane, recorded on a TODO record by a send (no ws), is gone from rex.
// A pane rex still lists is kept whatever its agent's status; a rex read failure leaves it too.
func (g *gatherer) paneGone(ctx context.Context, pane string) (gone bool, reason string) {
	p, err := g.Rex.PaneGet(ctx, pane)
	switch {
	case rex.Code(err) == rex.PaneNotFound:
		return true, ""
	case err != nil:
		return false, "rex: " + err.Error()
	case p.Kind != "" && p.Status != "":
		return false, fmt.Sprintf("pane %s is still in rex (%s %s)", pane, p.Kind, p.Status)
	case p.Kind != "":
		return false, fmt.Sprintf("pane %s is still in rex (%s)", pane, p.Kind)
	default:
		return false, fmt.Sprintf("pane %s is still in rex", pane)
	}
}

// closeTab closes the tab of pane, where a fresh dispatch in workspace ws started its
// agent, under dispatch.CloseTab's guards. It returns the tab it closed, "" when the pane or its
// tab was gone already; or why the pane stays, for this refresh, or for good when its agent was
// renamed.
func (g *gatherer) closeTab(ctx context.Context, pane, ws string) (tab, reason string) {
	tab, err := dispatch.CloseTab(ctx, g.Rex, g.agents, pane, ws)
	var kept *dispatch.Kept
	switch {
	case errors.As(err, &kept):
		return "", err.Error()
	case err != nil:
		return "", err.Error() + "; retried next refresh"
	}
	return tab, ""
}

// triageAgents closes the tab of each triage's own agent (ADR 0027) once the triage is over: its
// record is DONE or DROPPED, or this refresh moves it there as its issue left triage. It plans
// dropping the pane from the record. A record WAITING on the developer keeps both. An agent
// that is working or blocked, or a tab with another pane, keeps the pane for a later refresh.
// Another agent in the pane, one the developer renamed or a session's that a send reused, keeps
// its tab for good, and the record only drops the pane.
func (g *gatherer) triageAgents(ctx context.Context, recs []*record.Record, p *Plan) {
	cfg := config.Config{Harness: g.Run.Harnesses, Models: g.Models}
	for _, rec := range recs {
		if rec.Kind != record.KindTriage || rec.Pane == "" || rec.WS != "" {
			continue
		}
		if rec.Open() && !p.closes(rec.Ref) {
			continue
		}
		m := move{Applied: Applied{Item: rec.ID, From: rec.State.String(), To: rec.State.String(), Pane: rec.Pane},
			from: rec.State, state: rec.State, kind: rec.Kind, summary: rec.Summary, pane: rec.Pane}
		if rec.Ref != (tracker.Ref{}) {
			m.Ref = rec.Ref.String()
		}
		tab, err := dispatch.CloseOwnTab(ctx, g.Rex, g.agents, rec.Pane, func(a agent) bool {
			return send.IsTriageAgent(cfg, rec.Repo, a)
		})
		var kept *dispatch.Kept
		switch {
		case errors.As(err, &kept) && kept.Status == "": // not the triage's agent: the pane is dropped
		case err != nil:
			p.skipped = append(p.skipped, Skipped{Item: rec.ID, Ref: m.Ref, Reason: err.Error()})
			continue
		}
		m.Tab = tab
		p.moves = append(p.moves, m)
	}
}

// closes reports whether the plan's triage step moves the record of ref to DONE. A record with no
// ref is never its to move.
func (p Plan) closes(ref tracker.Ref) bool {
	return ref != (tracker.Ref{}) && slices.ContainsFunc(p.triage, func(o triageOp) bool {
		return o.closing && strings.EqualFold(o.ref.String(), ref.String())
	})
}

type agent = rex.Agent

// agents lists rex's agents, once per refresh.
func (g *gatherer) agents(ctx context.Context) ([]agent, error) {
	if !g.agentsRead {
		g.agentList, g.agentsErr = g.Rex.AgentList(ctx)
		g.agentsRead = true
	}
	return g.agentList, g.agentsErr
}

// readLines is how much of an agent's recent output refresh reads for a reply.
const readLines = 400

// reply reads the agent in pane, which the send of record id's prompt recorded, for its reply to
// the prompt. It returns the reply's GitHub links not in the item's line already, or why there
// are none to record.
func (g *gatherer) reply(ctx context.Context, id, pane, title string) (links []string, reason string) {
	if pane == "" {
		return nil, "no pane recorded to read a reply from"
	}
	who := "pane " + pane
	agents, err := g.agents(ctx)
	if err != nil {
		return nil, "rex: " + err.Error()
	}
	i := slices.IndexFunc(agents, func(a agent) bool { return a.Pane == pane })
	if i < 0 {
		return nil, "rex: no agent in " + who
	}
	a := agents[i]
	if a.Status != rex.Idle && a.Status != rex.Done {
		return nil, fmt.Sprintf("the agent in %s is %s", who, a.Status)
	}
	text, err := g.Rex.AgentRead(ctx, a.Pane, readLines)
	if err != nil {
		return nil, "rex: " + err.Error()
	}
	all, ok := replyLinks(string(text), id)
	if !ok {
		return nil, fmt.Sprintf("no prompt for %s in the recent output of %s", id, who)
	}
	had := githubLinks(title)
	for _, l := range all {
		if !slices.Contains(had, l) {
			links = append(links, l)
		}
	}
	if len(links) == 0 {
		return nil, "no reply links from " + who + " yet"
	}
	return links, ""
}
