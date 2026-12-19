package tools

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/firefly-engineering/quartermaster/internal/rex"
	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
	"github.com/firefly-engineering/quartermaster/worklog/internal/refresh"
)

// decisionsBucket is the bucket of what only the user can settle.
const decisionsBucket = "Decisions for you"

// stuckPrefix starts the summary of a WAITING item whose dispatch escalated and waits on a
// human to start it (spec §9.2, §11).
const stuckPrefix = "stuck:"

// questionPrefix starts the summary of a WAITING item that asks the user something.
const questionPrefix = "question:"

// AttentionInput is attention's input.
type AttentionInput struct {
	Date string `json:"date,omitempty" jsonschema:"the date of the note to read, YYYY-MM-DD; today (UTC) when absent"`
}

// AttentionOutput is attention's result.
type AttentionOutput struct {
	InSession []InSessionView `json:"in_session" jsonschema:"every agent pane reporting blocked, with the work item whose marker records it"`
	Async     []AsyncView     `json:"async" jsonschema:"every WAITING item whose summary starts question:, stuck: or stalled:, and every open item in Decisions for you, Triage, Rituals or Bosun"`
	Warnings  []string        `json:"warnings,omitempty" jsonschema:"why a half could not be read: rex is not available, or the note has parse errors"`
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

// AsyncView is a work item, or a decision entry, that waits on the user.
type AsyncView struct {
	Project string `json:"project" jsonschema:"owner/repo"`
	Item    string `json:"item,omitempty" jsonschema:"the work item id; absent for a bucket entry with none"`
	Title   string `json:"title"`
	State   string `json:"state"`
	Why     string `json:"why" jsonschema:"question: a WAITING item asking something; stuck: a WAITING item whose dispatch escalated; stalled: a WAITING item whose fresh worker went idle without moving it, its pane is what jump takes; decision: an item of Decisions for you; triage: an open item of Triage; ritual: an open item of Rituals, a due ritual; event: an open item of Bosun, an event of a tick that belongs to no project"`
	Text    string `json:"text,omitempty" jsonschema:"why question: the question, the item's summary after question:; why stuck: the summary after stuck:; why stalled: the summary after stalled:; why ritual: the check's reason"`
	Ref     string `json:"ref,omitempty" jsonschema:"why triage or stuck: the issue the item's title links, owner/repo#N or <workspace>/<TEAM>-<N>, where it has one"`
	Tier    string `json:"tier,omitempty" jsonschema:"why stuck: the item's tier, which routes a fresh dispatch"`
	Pane    string `json:"pane,omitempty" jsonschema:"the pane its marker records, where known: what jump takes"`
	Scope   string `json:"scope,omitempty" jsonschema:"why ritual: what a lapse blocks, global, harness:<name> or project:<owner/repo>"`
}

// attention lists what waits on the user (ADR 0014): blocked agent panes, read from rex, and
// the note's questions and decisions. It never writes. Rex failing leaves the note's half.
func (d Deps) attention(ctx context.Context, in AttentionInput) (AttentionOutput, error) {
	_, src, err := d.readDay(in.Date)
	if err != nil {
		return AttentionOutput{}, err
	}
	n, perr := note.Parse(src)
	out := AttentionOutput{InSession: []InSessionView{}, Async: []AsyncView{}}
	if perr != nil {
		out.Warnings = append(out.Warnings, fmt.Sprintf("the note has parse errors, so some items may be missing: %v", perr))
	}
	byPane := map[string]located{}
	for _, l := range locate(n) {
		if l.item != nil && l.item.Dispatch != nil && l.item.Dispatch.Pane != "" {
			byPane[l.item.Dispatch.Pane] = l
		}
	}

	rc := rex.New(d.Rex, d.Env)
	agents, err := rc.AgentList(ctx)
	var labels map[string]string
	if err == nil {
		labels, err = workspaceLabels(ctx, rc)
	}
	if err != nil {
		out.Warnings = append(out.Warnings, "in-session items are missing: "+err.Error())
	}
	for _, a := range agents {
		if a.Status != rex.Blocked {
			continue
		}
		v := InSessionView{Pane: a.Pane, Agent: a.Kind, Name: a.Name, Workspace: labels[a.Workspace]}
		if l, ok := byPane[a.Pane]; ok {
			v.Item, v.Project, v.Title = l.item.ID, l.repo, l.item.Bare
		}
		out.InSession = append(out.InSession, v)
	}

	for _, l := range locate(n) {
		v := AsyncView{Project: l.repo, State: stateName(l.icon), Title: l.title}
		open := l.icon != note.IconDone && l.icon != note.IconDropped
		if it := l.item; it != nil {
			v.Item = it.ID
			if it.Dispatch != nil {
				v.Pane = it.Dispatch.Pane
			}
			_, summary := note.SplitSummary(it.Title)
			if q, ok := strings.CutPrefix(summary, questionPrefix); ok && l.icon == note.IconWaiting {
				v.Why, v.Text = "question", strings.TrimSpace(q)
			} else if q, ok := strings.CutPrefix(summary, stuckPrefix); ok && l.icon == note.IconWaiting {
				v.Why, v.Text, v.Tier = "stuck", strings.TrimSpace(q), it.Tier
			} else if q, ok := strings.CutPrefix(summary, refresh.StalledPrefix); ok && l.icon == note.IconWaiting {
				v.Why, v.Text = "stalled", strings.TrimSpace(q)
			}
		}
		if v.Why == "" && l.bucket == decisionsBucket && open {
			v.Why = "decision"
		}
		if v.Why == "" && l.bucket == note.TriageBucket && open {
			v.Why = "triage"
		}
		if (v.Why == "triage" || v.Why == "stuck") && l.item != nil {
			v.Ref = l.item.Ref
		}
		if v.Why != "" {
			out.Async = append(out.Async, v)
		}
	}
	if n.Rituals != nil {
		for _, it := range n.Rituals.Items {
			if it.Icon == note.IconDone || it.Icon == note.IconDropped {
				continue
			}
			name := strings.TrimPrefix(it.ID, note.RitualPrefix)
			_, summary := note.SplitSummary(it.Title)
			out.Async = append(out.Async, AsyncView{
				Item: it.ID, Title: name, State: stateName(it.Icon), Why: "ritual",
				Scope: ritualScope(d.Config.Rituals, name), Text: summary,
			})
		}
	}
	if n.Bosun != nil {
		for _, it := range n.Bosun.Items {
			if it.Icon == note.IconDone || it.Icon == note.IconDropped {
				continue
			}
			_, summary := note.SplitSummary(it.Title)
			out.Async = append(out.Async, AsyncView{
				Item: it.ID, Title: it.Bare, State: stateName(it.Icon), Why: "event", Text: summary,
			})
		}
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

// located is a work item, or a bucket entry with no id, with where the note puts it. An entry
// has no item.
type located struct {
	repo, bucket string // bucket is "" for an item of a Part
	line         int
	item         *note.Item
	icon         note.Icon
	title        string
}

// locate lists every work item and bucket entry of n, in note order within each project: its
// Parts' items, then its buckets'.
func locate(n *note.Note) []located {
	var out []located
	for _, p := range n.Projects {
		for _, pt := range p.Parts {
			for _, it := range pt.Items {
				out = append(out, located{repo: p.Repo, item: it, line: it.Line, icon: it.Icon, title: it.Bare})
			}
		}
		if p.Remains == nil {
			continue
		}
		for _, b := range p.Remains.Buckets {
			start := len(out)
			for _, it := range b.Items {
				out = append(out, located{repo: p.Repo, bucket: b.Name, item: it, line: it.Line, icon: it.Icon, title: it.Bare})
			}
			for _, e := range b.Entries {
				out = append(out, located{repo: p.Repo, bucket: b.Name, line: e.Line, icon: e.Icon, title: e.Text})
			}
			slices.SortStableFunc(out[start:], func(a, b located) int { return a.line - b.line })
		}
	}
	return out
}
