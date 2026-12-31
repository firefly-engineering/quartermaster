package tools

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/firefly-engineering/quartermaster/internal/rex"
	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/machine"
	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
	"github.com/firefly-engineering/quartermaster/worklog/internal/refresh"
	"github.com/firefly-engineering/quartermaster/worklog/internal/viewmodel"
)

// AttentionInput is attention's input.
type AttentionInput struct {
	Date string `json:"date,omitempty" jsonschema:"ignored: records are not dated; accepted so a caller that passes one keeps working"`
}

// AttentionOutput is attention's result.
type AttentionOutput struct {
	InSession []InSessionView `json:"in_session" jsonschema:"every agent pane reporting blocked (with the record whose dispatch marker records it), except that a sandboxed, unattended record's pane appears only once it has been blocked longer than [refresh] blocked_after"`
	Async     []AsyncView     `json:"async" jsonschema:"every open record that is WAITING on the developer (its phase question, stuck, stalled, exited or refused-report, a run to review before publishing, one whose publish was refused, or one whose publish is held for the signing agent for longer than [refresh] held_after), and every open record labelled decision, triage, ritual or event"`
	Warnings  []string        `json:"warnings,omitempty" jsonschema:"why a half could not be read: rex is not available, here or on another machine, or a record could not be read; and each sandboxed, unattended blocked pane held out of in_session that no refresh has timed yet"`
}

// InSessionView is a blocked agent pane.
type InSessionView struct {
	Pane        string `json:"pane" jsonschema:"the pane, <session_id>/<block_id>: what jump takes, with --machine when pane_machine is set"`
	PaneMachine string `json:"pane_machine,omitempty" jsonschema:"the configured machine whose rex has the pane; absent for this one"`
	Agent       string `json:"agent" jsonschema:"the program in the pane, as claude"`
	Name        string `json:"name,omitempty" jsonschema:"the agent's name, its block's label"`
	Workspace   string `json:"workspace,omitempty" jsonschema:"the pane's workspace label"`
	Item        string `json:"item,omitempty" jsonschema:"the work item whose marker records the pane; absent when none does"`
	Project     string `json:"project,omitempty" jsonschema:"that item's project, owner/repo"`
	Title       string `json:"title,omitempty" jsonschema:"that item's title"`
}

// AsyncView is a record that waits on the user.
type AsyncView struct {
	Project string `json:"project,omitempty" jsonschema:"the record's project, owner/repo; absent for a record with none"`
	Item    string `json:"item" jsonschema:"the record id"`
	Title   string `json:"title"`
	State   string `json:"state"`
	Stage   string `json:"stage,omitempty" jsonschema:"which agent's turn the item's run is at: implement, rework, review, respond or publish; absent with no run"`
	Why     string `json:"why" jsonschema:"blocked: an item whose agent waited at a prompt when last seen, on a machine that does not answer now; question: a WAITING item asking something; stuck: a WAITING item whose dispatch escalated; stalled: a WAITING item whose fresh worker went idle without moving it (text starting report skipped: names why a sandboxed run's report was refused), its pane is what jump takes; exited: a WAITING item whose fresh worker is gone without moving it; review before publishing: a sandboxed run whose changes the developer is to review before they are published, what stopped it in text; publish refused: one the publisher refused for what no review passes, why in text; publish held: a run whose publish the signing agent has kept from being signed for longer than [refresh] held_after, what to check in text; decision, triage, ritual or event: an open record with that label (a due ritual, an event of a tick)"`
	Text    string `json:"text,omitempty" jsonschema:"why question, stuck, stalled or exited: the item's summary, without its leading question:, stuck:, stalled: or worker exited:; why review before publishing or publish refused: the question it asks, with what was changed and what each choice does, or for a record from before it kept that, the reason in its summary; why publish held: the reason, what to check and since when; why ritual: the check's reason"`
	Ref     string `json:"ref,omitempty" jsonschema:"why triage or stuck: the issue the item's title links, owner/repo#N or <workspace>/<TEAM>-<N>, where it has one"`
	Tier    string `json:"tier,omitempty" jsonschema:"why stuck: the item's tier, which routes a fresh dispatch"`
	Pane    string `json:"pane,omitempty" jsonschema:"the pane its marker records, where known: jump takes the item"`
	// PaneMachine and Machine are viewmodel.Row's.
	PaneMachine string `json:"pane_machine,omitempty" jsonschema:"the configured machine whose rex has the pane; absent for this one"`
	Machine     string `json:"machine,omitempty" jsonschema:"the configured machine the item's run is on; absent for this one, or with no run"`
	// Choices are record.Choices, as a developer or their agent makes them.
	Choices []string `json:"choices,omitempty" jsonschema:"why review before publishing or publish refused: what the developer can do with the run: review (worklog review <id>, only for the first: its comments go back to a new agent, and with none it may be published) and send back (a new agent takes up what stopped it, in the same checkout); each is a link of the item's row on the dashboard, and only the developer's to make"`
	Scope   string   `json:"scope,omitempty" jsonschema:"why ritual: what a lapse blocks, global, harness:<name> or project:<owner/repo>"`
}

// attention lists what waits on the user (ADR 0014): blocked agent panes, read from the rex of every
// machine, and
// the open records that ask something or wait on a decision, as the dashboard's view model has them
// (ADR 0031), those of a project switched off included. It never writes. Rex failing
// leaves the records' half.
func (d Deps) attention(ctx context.Context, _ AttentionInput) (AttentionOutput, error) {
	out := AttentionOutput{InSession: []InSessionView{}, Async: []AsyncView{}}
	// A pane is told by the record of open work that names it. What waits is the view model's to
	// say, less the manual actions, which are the developer's own and no agent's (spec §6).
	rs, err := d.records().List(func(r *record.Record) bool { return !closed(r) && r.Kind != record.KindAction })
	if err != nil {
		out.Warnings = append(out.Warnings, fmt.Sprintf("some records could not be read, so some items may be missing: %v", err))
	}
	type place struct{ machine, pane string } // an id is a pane's on its own machine alone
	byPane := map[place]*record.Record{}
	for _, r := range rs {
		if r.Pane == "" {
			continue
		}
		at := place{pane: r.Pane}
		if d.paneAway(r) {
			at.machine = r.PaneMachine
		}
		byPane[at] = r
	}

	servers := machine.NewServers(d.Host.Rex, machine.Rexes(d.Machines))
	servers.Ask(ctx)
	blocked := refresh.LoadBlockedPanes(d.StateDir)
	now := time.Now().UTC()
	if d.Now != nil {
		now = d.Now().UTC()
	}
	after := time.Duration(d.Config.Refresh.BlockedAfter)
	for _, name := range append([]string{""}, slices.Sorted(maps.Keys(d.Machines))...) {
		at := servers.On(name)
		agents, err := at.Agents(ctx)
		var labels map[string]string
		if err == nil {
			labels, err = workspaceLabels(ctx, at.Rex)
		}
		if err != nil {
			on := ""
			if name != "" {
				on = " of machine " + name
			}
			out.Warnings = append(out.Warnings, "in-session items"+on+" are missing: "+err.Error())
		}
		for _, a := range agents {
			if !a.IsBlocked() {
				continue
			}
			v := InSessionView{Pane: a.Pane, PaneMachine: name, Agent: a.Kind, Name: a.Name, Workspace: labels[a.Workspace]}
			if r, ok := byPane[place{name, a.Pane}]; ok {
				if !blocked.WaitsOnDeveloper(r, d.published, now, after) {
					if blocked.Untimed(r, d.published) {
						out.Warnings = append(out.Warnings, fmt.Sprintf("pane %s of %s reports blocked and no refresh has timed it yet: it is listed once a refresh has seen it blocked longer than [refresh] blocked_after; if this lasts, refresh is not running or cannot write blocked-panes.json", a.Pane, r.ID))
					}
					continue
				}
				v.Item, v.Project, v.Title = r.ID, r.Repo, r.Title
			}
			out.InSession = append(out.InSession, v)
		}
	}

	// Whatever the dashboard's view filter hides: this is asked for everything that waits.
	for _, r := range viewmodel.Of(viewmodel.In{Records: rs, Config: d.Config}).Waits {
		v := AsyncView{Project: r.Repo, Item: r.ID, Title: r.Title, State: r.State.String(), Pane: r.Pane, PaneMachine: r.PaneMachine, Machine: r.Machine, Stage: string(r.Stage), Why: string(r.Why)}
		switch r.Why {
		case viewmodel.WhyBlocked:
			if r.PaneMachine == "" || servers.On(r.PaneMachine).Why() == nil {
				continue // in_session has it, from rex
			}
			v.Text = viewmodel.AskBlocked // as far as is known
		case viewmodel.WhyRefused, viewmodel.WhyToReview:
			v.Text = cmp.Or(r.Question, r.Reason)
			for _, a := range r.Actions {
				if a.Verb == viewmodel.VerbSendBack || a.Verb == viewmodel.VerbReview {
					v.Choices = append(v.Choices, a.Label)
				}
			}
		case viewmodel.WhyHeld:
			v.Text = r.Ask + " Held since " + r.HeldSince + "."
		case viewmodel.WhyStuck:
			v.Text, v.Tier, v.Ref = r.Reason, r.Tier, r.Ref
		case viewmodel.WhyQuestion, viewmodel.WhyExited, viewmodel.WhyStalled:
			v.Text = r.Reason
		case viewmodel.Why(record.KindTriage):
			v.Ref = r.Ref
		case viewmodel.Why(record.KindRitual):
			v.Text = r.Summary
			if r.Ritual != "" {
				v.Title, v.Scope = r.Ritual, ritualScope(d.Config.Rituals, r.Ritual)
			}
		case viewmodel.Why(record.KindEvent):
			v.Text = r.Summary
		}
		out.Async = append(out.Async, v)
	}
	return out, nil
}

// ritualScope is the scope of the configured ritual called name; "" when none is, as for an item
// whose ritual was since removed from the config. The title is the renderer's to write: nothing
// here parses it (spec §4.1).
func ritualScope(rituals []config.Ritual, name string) string {
	for _, r := range rituals {
		if r.Name == name {
			return r.Scope
		}
	}
	return ""
}

// workspaceLabels maps each rex session's id to its label.
func workspaceLabels(ctx context.Context, rc rex.Client) (map[string]string, error) {
	ws, err := rc.WorkspaceList(ctx)
	if err != nil {
		return nil, err
	}
	m := make(map[string]string, len(ws))
	for _, w := range ws {
		m[w.ID] = w.Label
	}
	return m, nil
}
