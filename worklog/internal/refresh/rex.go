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
	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
	"github.com/firefly-engineering/quartermaster/worklog/internal/run"
	"github.com/firefly-engineering/quartermaster/worklog/internal/send"
)

// paneGone reports whether pane, recorded on a TODO record by a send (no ws) or on a WAITING run, is gone from rex.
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
//
// A pane on another machine stays, and so does what waits for its tab: this rex does not know it, and
// that machine's is not asked yet (https://github.com/firefly-engineering/quartermaster/issues/728).
func (g *gatherer) closeTab(ctx context.Context, rec *record.Record) (tab string, kept *dispatch.Kept, reason string) {
	if g.paneAway(rec) {
		return "", nil, fmt.Sprintf("its tab, pane %s, is on machine %s: refresh does not close one there yet", rec.Pane, rec.PaneMachine)
	}
	pane, ws := rec.Pane, rec.WS
	tab, err := dispatch.CloseTab(ctx, g.Rex, g.agents, pane, ws)
	switch {
	case errors.As(err, &kept):
		return "", kept, err.Error()
	case err != nil:
		return "", nil, err.Error() + "; retried next refresh"
	}
	return tab, nil, ""
}

// triageAgents closes the tabs of triages' own agents (ADR 0027): that in a record's pane once
// the triage is over, its record DONE or DROPPED, or this refresh moving it there as its issue
// left triage, and those in its old panes, whatever its kind and state, as it uses them no
// longer. It plans dropping each closed pane from the record. A record WAITING on the developer
// keeps its pane and its tab.
func (g *gatherer) triageAgents(ctx context.Context, recs []*record.Record, p *Plan) {
	cfg := config.Config{Harness: g.Harnesses, Models: g.Models}
	for _, rec := range recs {
		ref := ""
		if rec.Ref != (tracker.Ref{}) {
			ref = rec.Ref.String()
		}
		finished := !rec.Open() || (rec.Kind == record.KindTriage && p.closes(rec.Ref)) || p.movesToFinished(rec.ID)
		for _, pane := range rec.OldPanes {
			if pane == rec.Pane {
				continue // current again, by hand: never closed as an old one
			}
			tab, kept, unknown, reason := g.closeTriageTab(ctx, cfg, rec.Repo, pane)
			if reason != "" {
				if finished {
					g.noteKeptTab(rec, pane, kept, unknown, reason)
				}
				p.skipped = append(p.skipped, Skipped{Item: rec.ID, Ref: ref, Reason: reason})
				continue
			}
			p.oldPanes = append(p.oldPanes, oldPaneOp{id: rec.ID, pane: pane, tab: tab})
		}
		if rec.Kind != record.KindTriage || rec.Pane == "" || rec.WS != "" {
			continue
		}
		if rec.Open() && !p.closes(rec.Ref) {
			continue
		}
		tab, kept, unknown, reason := g.closeTriageTab(ctx, cfg, rec.Repo, rec.Pane)
		if reason != "" {
			g.noteKeptTab(rec, rec.Pane, kept, unknown, reason)
			p.skipped = append(p.skipped, Skipped{Item: rec.ID, Ref: ref, Reason: reason})
			continue
		}
		p.moves = append(p.moves, move{Applied: Applied{Applied: run.Applied{Item: rec.ID, Ref: ref, From: rec.State.String(), To: rec.State.String()}, Pane: rec.Pane, Tab: tab},
			from: rec.State, state: rec.State, kind: rec.Kind, summary: rec.Summary, pane: rec.Pane})
	}
}

// closeTriageTab closes the tab of pane, where a triage's own agent of project repo was. An empty
// reason says the record is done with the pane: tab is the one closed, "" when it was gone
// already, or when another agent is in the pane, one the developer renamed or a session's that a
// send reused, which keeps its tab for good. Otherwise reason is why the pane stays for a later
// refresh: the agent is working or blocked (kept != nil), the tab holds another pane
// (unknown == false), or rex failed (unknown == true).
func (g *gatherer) closeTriageTab(ctx context.Context, cfg config.Config, repo, pane string) (tab string, kept *dispatch.Kept, unknown bool, reason string) {
	tab, err := dispatch.CloseOwnTab(ctx, g.Rex, g.agents, pane, func(a agent) bool {
		return send.IsTriageAgent(cfg, repo, a)
	})
	switch {
	case errors.As(err, &kept) && kept.Status == "":
		return "", nil, false, ""
	case errors.As(err, &kept):
		return "", kept, false, err.Error()
	case errors.Is(err, dispatch.ErrOtherPanes):
		return "", nil, false, err.Error()
	case err != nil:
		return "", nil, true, err.Error()
	}
	return tab, nil, false, ""
}

// oldPaneOp drops pane from a record's old panes, its tab being closed or no longer ours.
type oldPaneOp struct{ id, pane, tab string }

// applyOldPanes drops the old panes Gather is done with, after the other changes: one that is
// the record's pane again stays.
func (p Plan) applyOldPanes(tx *record.Tx) (applied []Applied, skipped []Skipped, err error) {
	for _, op := range p.oldPanes {
		r, err := tx.Get(op.id)
		if errors.Is(err, record.ErrNotFound) {
			continue
		}
		if err != nil {
			skipped = append(skipped, Skipped{Item: op.id, Reason: err.Error()})
			continue
		}
		if r.Pane == op.pane || !slices.Contains(r.OldPanes, op.pane) {
			continue
		}
		r.DropOldPane(op.pane)
		if err := tx.Update(r); err != nil {
			return applied, skipped, err
		}
		a := Applied{Applied: run.Applied{Item: r.ID, From: r.State.String(), To: r.State.String()}, Pane: op.pane, Tab: op.tab}
		if r.Ref != (tracker.Ref{}) {
			a.Ref = r.Ref.String()
		}
		applied = append(applied, a)
	}
	return applied, skipped, nil
}

// closes reports whether the plan's triage step moves the record of ref to DONE. A record with no
// ref is never its to move.
func (p Plan) closes(ref tracker.Ref) bool {
	return ref != (tracker.Ref{}) && slices.ContainsFunc(p.triage, func(o triageOp) bool {
		return o.closing && strings.EqualFold(o.ref.String(), ref.String())
	})
}

// movesToFinished reports whether the plan moves record id to DONE or DROPPED.
func (p Plan) movesToFinished(id string) bool {
	return slices.ContainsFunc(p.moves, func(m move) bool {
		return m.Item == id && (m.state == note.Done || m.state == note.Dropped)
	})
}

// paneAway reports whether rec's pane is on another machine than this one.
func (r Reconciler) paneAway(rec *record.Record) bool {
	return r.Run.PaneAway != nil && r.Run.PaneAway(rec)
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
