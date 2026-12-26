package tools

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/firefly-engineering/quartermaster/internal/rex"
	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
	"github.com/firefly-engineering/quartermaster/worklog/internal/refresh"
)

// AttentionInput is attention's input.
type AttentionInput struct {
	Date string `json:"date,omitempty" jsonschema:"ignored: records are not dated; accepted so a caller that passes one keeps working"`
}

// AttentionOutput is attention's result.
type AttentionOutput struct {
	InSession []InSessionView `json:"in_session" jsonschema:"every agent pane reporting blocked (with the record whose dispatch marker records it), except that a sandboxed, unattended record's pane appears only once it has been blocked longer than [refresh] blocked_after"`
	Async     []AsyncView     `json:"async" jsonschema:"every open record that is WAITING on the developer (its phase question, stuck, stalled, exited or refused-report, or its publish refused), and every open record labelled decision, triage, ritual or event"`
	Warnings  []string        `json:"warnings,omitempty" jsonschema:"why a half could not be read: rex is not available, or a record could not be read; and each sandboxed, unattended blocked pane held out of in_session that no refresh has timed yet"`
}

// InSessionView is a blocked agent pane.
type InSessionView struct {
	Pane      string `json:"pane" jsonschema:"the pane, <session_id>/<block_id>: what jump takes"`
	Agent     string `json:"agent" jsonschema:"the program in the pane, as claude"`
	Name      string `json:"name,omitempty" jsonschema:"the agent's name, its block's label"`
	Workspace string `json:"workspace,omitempty" jsonschema:"the pane's workspace label"`
	Item      string `json:"item,omitempty" jsonschema:"the work item whose marker records the pane; absent when none does"`
	Project   string `json:"project,omitempty" jsonschema:"that item's project, owner/repo"`
	Title     string `json:"title,omitempty" jsonschema:"that item's title"`
}

// AsyncView is a record that waits on the user.
type AsyncView struct {
	Project string `json:"project,omitempty" jsonschema:"the record's project, owner/repo; absent for a record with none"`
	Item    string `json:"item" jsonschema:"the record id"`
	Title   string `json:"title"`
	State   string `json:"state"`
	Stage   string `json:"stage,omitempty" jsonschema:"which agent's turn the item's run is at: implement, rework, review, respond or publish; absent with no run"`
	Why     string `json:"why" jsonschema:"question: a WAITING item asking something; stuck: a WAITING item whose dispatch escalated; stalled: a WAITING item whose fresh worker went idle without moving it (text starting report skipped: names why a sandboxed run's report was refused), its pane is what jump takes; exited: a WAITING item whose fresh worker is gone without moving it; publish refused: a sandboxed run whose changes the publisher refused, the gate and why in text (worklog publish <id> --force passes deny, size and review); decision, triage, ritual or event: an open record with that label (a due ritual, an event of a tick)"`
	Text    string `json:"text,omitempty" jsonschema:"why question, stuck, stalled, exited or publish refused: the item's summary, without its leading question:, stuck:, stalled:, worker exited: or publish refused:; why ritual: the check's reason"`
	Ref     string `json:"ref,omitempty" jsonschema:"why triage or stuck: the issue the item's title links, owner/repo#N or <workspace>/<TEAM>-<N>, where it has one"`
	Tier    string `json:"tier,omitempty" jsonschema:"why stuck: the item's tier, which routes a fresh dispatch"`
	Pane    string `json:"pane,omitempty" jsonschema:"the pane its marker records, where known: what jump takes"`
	// Choices are record.Choices, as a developer or their agent makes them.
	Choices []string `json:"choices,omitempty" jsonschema:"why publish refused: what the developer can do with the run: send back (a new agent takes up what was refused, in the same checkout) and, where --force passes the gate, publish anyway (worklog publish --force <id>); each is a link of the item's row on the dashboard, and only the developer's to make"`
	Scope   string   `json:"scope,omitempty" jsonschema:"why ritual: what a lapse blocks, global, harness:<name> or project:<owner/repo>"`
}

// attention lists what waits on the user (ADR 0014): blocked agent panes, read from rex, and
// the open records that ask something or wait on a decision. It never writes. Rex failing
// leaves the records' half.
func (d Deps) attention(ctx context.Context, _ AttentionInput) (AttentionOutput, error) {
	out := AttentionOutput{InSession: []InSessionView{}, Async: []AsyncView{}}
	rs, err := d.records().List(func(r *record.Record) bool { return !closed(r) && r.Kind != record.KindAction })
	if err != nil {
		out.Warnings = append(out.Warnings, fmt.Sprintf("some records could not be read, so some items may be missing: %v", err))
	}
	byPane := map[string]*record.Record{}
	for _, r := range rs {
		if r.Pane != "" {
			byPane[r.Pane] = r
		}
	}

	rc := d.Host.Rex
	agents, err := rc.AgentList(ctx)
	var labels map[string]string
	if err == nil {
		labels, err = workspaceLabels(ctx, rc)
	}
	if err != nil {
		out.Warnings = append(out.Warnings, "in-session items are missing: "+err.Error())
	}
	blocked := refresh.LoadBlockedPanes(d.StateDir)
	now := time.Now().UTC()
	if d.Now != nil {
		now = d.Now().UTC()
	}
	after := time.Duration(d.Config.Refresh.BlockedAfter)
	for _, a := range agents {
		if !a.IsBlocked() {
			continue
		}
		v := InSessionView{Pane: a.Pane, Agent: a.Kind, Name: a.Name, Workspace: labels[a.Workspace]}
		if r, ok := byPane[a.Pane]; ok {
			if !blocked.WaitsOnDeveloper(r, d.Config.Harness, now, after) {
				if blocked.Untimed(r, d.Config.Harness) {
					out.Warnings = append(out.Warnings, fmt.Sprintf("pane %s of %s reports blocked and no refresh has timed it yet: it is listed once a refresh has seen it blocked longer than [refresh] blocked_after; if this lasts, refresh is not running or cannot write blocked-panes.json", a.Pane, r.ID))
				}
				continue
			}
			v.Item, v.Project, v.Title = r.ID, r.Repo, r.Title
		}
		out.InSession = append(out.InSession, v)
	}

	for _, r := range rs {
		v := AsyncView{Project: r.Repo, Item: r.ID, Title: r.Title, State: r.State.String(), Pane: r.Pane, Stage: string(r.Stage)}
		waiting := r.State == note.Waiting
		switch {
		case r.Phase == record.PhaseRefused:
			v.Why, v.Text = "publish refused", r.Reason()
			for _, c := range r.Choices() {
				v.Choices = append(v.Choices, c.Label())
			}
		case waiting && r.Phase == record.PhaseQuestion:
			v.Why, v.Text = "question", r.Reason()
		case waiting && r.Phase == record.PhaseStuck:
			v.Why, v.Text, v.Tier = "stuck", r.Reason(), r.Tier
			v.Ref = refString(r)
		case waiting && r.Phase == record.PhaseExited:
			v.Why, v.Text = "exited", r.Reason()
		case waiting && r.Phase.Traits().WaitsOnDeveloper:
			v.Why, v.Text = "stalled", r.Reason()
		case r.Kind == record.KindDecision:
			v.Why = "decision"
		case r.Kind == record.KindTriage:
			v.Why, v.Ref = "triage", refString(r)
		case r.Kind == record.KindRitual:
			name := strings.TrimPrefix(r.ID, note.RitualPrefix)
			v.Why, v.Title, v.Text, v.Scope = "ritual", name, r.Summary, ritualScope(d.Config.Rituals, name)
		case r.Kind == record.KindEvent:
			v.Why, v.Text = "event", r.Summary
		default:
			continue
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
