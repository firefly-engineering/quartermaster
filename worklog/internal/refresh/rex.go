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
	"github.com/firefly-engineering/quartermaster/worklog/internal/machine"
	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
	"github.com/firefly-engineering/quartermaster/worklog/internal/run"
	"github.com/firefly-engineering/quartermaster/worklog/internal/send"
)

// paneGone reports whether the pane of rec, a TODO record's from a send (no ws) or a WAITING run's, is gone
// from the rex of its machine.
// A pane rex still lists is kept whatever its agent's status; a rex read failure leaves it too.
func (g *gatherer) paneGone(ctx context.Context, rec *record.Record) (gone bool, reason string) {
	pane := rec.Pane
	p, err := g.server(rec).Rex.PaneGet(ctx, pane)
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

// closeTab closes the tab of rec's pane, on its machine, where a fresh dispatch in rec's workspace started
// its agent, under dispatch.CloseTab's guards. It returns the tab it closed, "" when the pane or its
// tab was gone already; or why the pane stays, for this refresh, or for good when its agent was
// renamed.
func (g *gatherer) closeTab(ctx context.Context, rec *record.Record) (tab string, kept *dispatch.Kept, reason string) {
	at := g.server(rec)
	tab, err := dispatch.CloseTab(ctx, at.Rex, at.Agents, rec.Pane, rec.WS)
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
// keeps its pane and its tab. The old panes are on this machine (record.Record.SetPane); the record's own is asked
// about on its machine, as any other.
func (g *gatherer) triageAgents(ctx context.Context, recs []*record.Record, p *Plan) {
	cfg := config.Config{Harness: g.Harnesses, Models: g.Models}
	for _, rec := range recs {
		ref := ""
		if rec.Ref != (tracker.Ref{}) {
			ref = rec.Ref.String()
		}
		if g.silent(rec) {
			for _, pane := range append([]string{paneKey(rec)}, rec.OldPanes...) {
				g.noteKeptTab(rec, pane, nil, true, "")
			}
			continue
		}
		finished := !rec.Open() || (rec.Kind == record.KindTriage && p.closes(rec.Ref)) || p.movesToFinished(rec.ID)
		for _, pane := range rec.OldPanes {
			if pane == rec.Pane && !g.paneAway(rec) {
				continue // current again, by hand: never closed as an old one
			}
			tab, kept, unknown, reason := g.closeTriageTab(ctx, cfg, g.servers.On(""), rec.Repo, pane)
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
		tab, kept, unknown, reason := g.closeTriageTab(ctx, cfg, g.server(rec), rec.Repo, rec.Pane)
		if reason != "" {
			g.noteKeptTab(rec, paneKey(rec), kept, unknown, reason)
			p.skipped = append(p.skipped, Skipped{Item: rec.ID, Ref: ref, Reason: reason})
			continue
		}
		p.moves = append(p.moves, move{Applied: Applied{Applied: run.Applied{Item: rec.ID, Ref: ref, From: rec.State.String(), To: rec.State.String()}, Pane: rec.Pane, Tab: tab},
			from: rec.State, state: rec.State, kind: rec.Kind, summary: rec.Summary, pane: rec.Pane, paneOn: rec.PaneMachine})
	}
}

// closeTriageTab closes the tab of pane, which is on the server at, where a triage's own agent of project repo was. An empty
// reason says the record is done with the pane: tab is the one closed, "" when it was gone
// already, or when another agent is in the pane, one the developer renamed or a session's that a
// send reused, which keeps its tab for good. Otherwise reason is why the pane stays for a later
// refresh: the agent is working or blocked (kept != nil), the tab holds another pane
// (unknown == false), or rex failed (unknown == true).
func (g *gatherer) closeTriageTab(ctx context.Context, cfg config.Config, at *machine.Server, repo, pane string) (tab string, kept *dispatch.Kept, unknown bool, reason string) {
	tab, err := dispatch.CloseOwnTab(ctx, at.Rex, at.Agents, pane, func(a agent) bool {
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
		if r.Pane == op.pane && r.PaneMachine == "" || !slices.Contains(r.OldPanes, op.pane) {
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

// server is the rex server that has rec's pane, whose id says nothing on another.
func (g *gatherer) server(rec *record.Record) *machine.Server {
	if g.paneAway(rec) {
		return g.servers.On(rec.PaneMachine)
	}
	return g.servers.On("")
}

// silentOn is the machine of rec, its pane's or its checkouts', that does not answer; "" for none. One the
// configuration lacks is not silent: what is there stays, as notConfigured warns, and the rest goes on.
func (g *gatherer) silentOn(rec *record.Record) string {
	if g.paneAway(rec) && g.servers.On(rec.PaneMachine).Silent() {
		return rec.PaneMachine
	}
	away := g.Run.Away != nil && (g.Run.Away(rec, rec.WS) || g.Run.Away(rec, rec.SpareWS))
	if away && g.servers.On(rec.Machine).Silent() {
		return rec.Machine
	}
	return ""
}

// silent reports whether a machine of rec does not answer: nothing is known of the run, and its record is
// left as it is.
func (g *gatherer) silent(rec *record.Record) bool { return g.silentOn(rec) != "" }

// notConfigured warns of an agent of rec on a machine the configuration no longer has, whose checkout
// Unplaced has no line for; "" for none.
func (g *gatherer) notConfigured(rec *record.Record) string {
	if !rec.Open() || !g.paneAway(rec) || !g.server(rec).Unconfigured {
		return ""
	}
	return fmt.Sprintf("its pane is on machine %q, which the configuration no longer has: its agent is not looked at: "+
		"configure [machine.%s] again, or take the pane off the record", rec.PaneMachine, rec.PaneMachine)
}

// whole runs check, which judges rec, and takes back what it planned for rec when the machine rec has something
// on stopped answering meanwhile. A run that check settled is written already, and stays.
func (g *gatherer) whole(p *Plan, rec *record.Record, check func()) {
	moves, skipped, runs := len(p.moves), len(p.skipped), len(p.runs)
	if check(); p.err != nil || !g.silent(rec) {
		return
	}
	p.moves = p.moves[:moves]
	if len(p.runs) == runs {
		p.skipped = p.skipped[:skipped]
		g.left[rec.ID] = true
	}
}

// Unanswered is another machine that did not answer refresh, and the records it left as they are for that. A
// machine that stops answering midway has the ones that were not judged by then.
type Unanswered struct {
	Machine string   `json:"machine" jsonschema:"the configured machine"`
	Reason  string   `json:"reason" jsonschema:"what asking its rex server said"`
	Items   []string `json:"items,omitempty" jsonschema:"the ids of the records left as they are, whose agent or checkout is there"`
}

// unanswered is the machines that do not answer, with their records of recs.
func (g *gatherer) unanswered(recs []*record.Record) []Unanswered {
	var out []Unanswered
	for _, s := range g.servers.Silent() {
		u := Unanswered{Machine: s.Machine, Reason: s.Why().Error()}
		for _, rec := range recs {
			if g.left[rec.ID] && g.silentOn(rec) == s.Machine {
				u.Items = append(u.Items, rec.ID)
			}
		}
		out = append(out, u)
	}
	return out
}

// readLines is how much of an agent's recent output refresh reads for a reply.
const readLines = 400

// reply reads the agent in rec's pane, which the send of its prompt recorded, for its reply to the
// prompt. It returns the reply's GitHub links not in the item's line already, or why there
// are none to record.
func (g *gatherer) reply(ctx context.Context, rec *record.Record, title string) (links []string, reason string) {
	id, pane, at := rec.ID, rec.Pane, g.server(rec)
	if pane == "" {
		return nil, "no pane recorded to read a reply from"
	}
	who := "pane " + pane
	agents, err := at.Agents(ctx)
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
	text, err := at.Rex.AgentRead(ctx, a.Pane, readLines)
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
