// Package worklog is bosun's client of the worklog's CLI: `worklog note [--config <file>]
// <verb> [<json>]`, JSON in and out (spec §6). bosun never reads a note file itself.
package worklog

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync"
)

// Runner runs the worklog executable with args and returns its standard output.
type Runner = func(ctx context.Context, args ...string) ([]byte, error)

// Client calls the worklog through run.
type Client struct {
	run    Runner
	config string // the worklog's --config file, "" for its own default

	mu  sync.Mutex
	ids map[string]string // a NewItem's id to the id of the record the worklog made of it, when they differ
}

// New is a Client that runs the worklog through run, with its --config file when config is set.
func New(run Runner, config string) *Client { return &Client{run: run, config: config} }

// view is the part of day_read's output bosun uses: the journal's Parts by project, its
// objectives, and the open records, which are the work items (spec §4.5, §6).
type view struct {
	Note struct {
		Objectives []struct {
			Objective string `json:"objective"`
			DoneWhen  string `json:"done_when"`
			State     string `json:"state"`
		} `json:"objectives"`
		Projects []projectView `json:"projects"`
	} `json:"note"`
	Records []recordView `json:"records"`
}

// projectView is a project's section of the journal: its Parts.
type projectView struct {
	Repo  string `json:"repo"`
	Parts []struct {
		N     int    `json:"n"`
		Kind  string `json:"kind"`
		Title string `json:"title"`
		Icon  string `json:"icon"`
		Body  string `json:"body"`
	} `json:"parts"`
}

// recordView is the part of a record view bosun uses.
type recordView struct {
	ID       string `json:"id"`
	State    string `json:"state"`
	Title    string `json:"title"`
	Repo     string `json:"repo"`
	Ref      string `json:"ref"`
	Tier     string `json:"tier"`
	Kind     string `json:"kind"`
	Dispatch *struct {
		Pane string `json:"pane"`
		Ws   string `json:"ws"`
	} `json:"dispatch"`
}

// Project is what bosun reads of a project's section in today's note.
type Project struct {
	// Branches are the names of the checkouts the section's `fresh` dispatch markers record
	// (`ws=` paths' last element): `issue-<N>`, a Linear identifier, a private task's id or a batch's item id.
	// Each is the branch of a dispatch (spec §9.2).
	Branches map[string]bool
	// Refs maps a branch of Branches to the ref its work item's title links, as the note writes
	// it (`owner/repo#N`, `<workspace>/<TEAM>-<N>`, `beadwork:owner/repo/<task>`), for the items
	// that link one. A private child task `bw-a1b2.1` is checked out as `bw-a1b2-1`, so only
	// the item's ref says which task a branch is. The ref is not validated here.
	Refs map[string]string
	// NextPart is the number a new Part takes: one after the highest.
	NextPart int
}

// ErrNoSection is the error of reading a project's section of a note that has none for it.
var ErrNoSection = errors.New("no section")

// Project reads repo's section of today's note. A note with no section for repo is an
// [ErrNoSection] error.
func (c *Client) Project(ctx context.Context, repo string) (Project, error) {
	out, err := c.call(ctx, "read", map[string]any{})
	if err != nil {
		return Project{}, err
	}
	var v view
	if err := json.Unmarshal(out, &v); err != nil {
		return Project{}, fmt.Errorf("worklog note read: %w", err)
	}
	i := slices.IndexFunc(v.Note.Projects, func(p projectView) bool { return p.Repo == repo })
	if i < 0 {
		return Project{}, fmt.Errorf("today's note has no section for %s: %w", repo, ErrNoSection)
	}
	p := Project{Branches: map[string]bool{}, Refs: map[string]string{}, NextPart: 1}
	for _, pt := range v.Note.Projects[i].Parts {
		p.NextPart = max(p.NextPart, pt.N+1)
	}
	for _, r := range v.Records {
		if r.Repo == repo && r.Dispatch != nil && r.Dispatch.Ws != "" {
			branch := filepath.Base(r.Dispatch.Ws)
			p.Branches[branch] = true
			if r.Ref != "" {
				p.Refs[branch] = r.Ref
			}
		}
	}
	return p, nil
}

// Part is a Part to write whole (part_write).
type Part struct {
	Repo  string `json:"repo"`
	N     int    `json:"n"`
	Kind  string `json:"kind"`
	Title string `json:"title,omitempty"`
	Icon  string `json:"icon"`
	Body  string `json:"body,omitempty"`
}

// WritePart writes p into today's note.
func (c *Client) WritePart(ctx context.Context, p Part) error {
	_, err := c.call(ctx, "part", p)
	return err
}

// ErrNoNote is the error of reading a day with no note: the worklog's `day_open` has not run.
var ErrNoNote = errors.New("no note for today")

// noNote is how the worklog's CLI starts the error of a read of a day with no note
// (`no note for <date> at <path>: day_open creates today's`). It has no code to match.
const noNote = "no note for "

// Terminal reports whether state, a work item's state as day_read names it, is DONE or DROPPED.
func Terminal(state string) bool { return state == "DONE" || state == "DROPPED" }

// Objective is one row of the objectives table.
type Objective struct {
	Text  string // the objective and its done-condition, as written
	State string // TODO, IN_PROGRESS, IN_REVIEW, WAITING, DONE or DROPPED
}

// Item is a work item of today's note, as day_read gives it.
type Item struct {
	Repo   string // the project section holding it, owner/repo; "" for an item of the note's Bosun section
	Bucket string // the bucket holding it, such as AgentQueue, or Bosun for the note-level section of that name
	ID     string
	State  string // TODO, IN_PROGRESS, IN_REVIEW, WAITING, DONE or DROPPED
	Ref    string // the issue or PR its title links, owner/repo#N or <workspace>/<TEAM>-<N>; "" for none
	Tier   string
	Pane   string // its dispatch marker's pane, "" for none
	Ws     string // its dispatch marker's checkout: the item has a live `fresh` dispatch while this is set
}

// Marked reports whether the item carries a dispatch marker, of a session or a fresh dispatch.
func (i Item) Marked() bool { return i.Pane != "" || i.Ws != "" }

// Day is what bosun reads of today's note for the dispatch pass.
type Day struct {
	Objectives []Objective
	Items      []Item // every work item with an id, in every project's buckets and the Bosun section
	Parts      []Part // every Part of every project, as written: a Part bosun wrote reads back whole
	// Titles maps an item's id to its title as day_read gives it, whole: with its ref's link, its
	// tier and its summary when it has them, as the note writes the line. For an item with none of
	// those, it is the title the item was written with.
	Titles map[string]string
}

// Day reads today's note (`read`). A day with no note is ErrNoNote.
func (c *Client) Day(ctx context.Context) (Day, error) {
	out, err := c.call(ctx, "read", map[string]any{})
	if err != nil {
		if strings.Contains(err.Error(), noNote) {
			return Day{}, fmt.Errorf("%w: %w", ErrNoNote, err)
		}
		return Day{}, err
	}
	var v view
	if err := json.Unmarshal(out, &v); err != nil {
		return Day{}, fmt.Errorf("worklog note read: %w", err)
	}
	d := Day{Titles: map[string]string{}}
	for _, o := range v.Note.Objectives {
		d.Objectives = append(d.Objectives, Objective{Text: o.Objective + " " + o.DoneWhen, State: o.State})
	}
	for _, p := range v.Note.Projects {
		for _, pt := range p.Parts {
			d.Parts = append(d.Parts, Part{Repo: p.Repo, N: pt.N, Kind: pt.Kind, Title: pt.Title, Icon: pt.Icon, Body: pt.Body})
		}
	}
	// The work items are the open records, whatever the day: day_read lists no closed one.
	for _, r := range v.Records {
		i := Item{Repo: r.Repo, Bucket: bucketOf(r), ID: r.ID, State: r.State, Ref: r.Ref, Tier: r.Tier}
		if r.Dispatch != nil {
			i.Pane, i.Ws = r.Dispatch.Pane, r.Dispatch.Ws
		}
		d.Items = append(d.Items, i)
		d.Titles[r.ID] = r.Title
	}
	return d, nil
}

// bucketOf is the bucket of the pre-records note a record stands for, which the callers still
// ask: an event or decision is *Decisions for you*, or the note-level Bosun section when it has
// no project; an issue or a send is the Agent queue.
func bucketOf(r recordView) string {
	switch r.Kind {
	case "event", "decision":
		if r.Repo == "" {
			return Bosun
		}
		return Decisions
	case "triage":
		return "Triage"
	case "ritual":
		return "Rituals"
	case "action":
		return "Actions"
	}
	return AgentQueue
}

// Prompt is a work item's prompt block, which a session dispatch sends.
type Prompt struct {
	To   string `json:"to"`   // the project whose session it goes to, owner/repo
	Text string `json:"text"` // the self-contained prompt
}

// NewItem is a work item to create (`item`, item_upsert), a record (spec §4.5), in TODO.
type NewItem struct {
	// ID is the record's id. A record with a Ref takes the id the worklog derives from it, which
	// may differ (a Linear or beadwork ref's): the client then translates this id on Dispatch and
	// Transition. A record with no Ref needs it.
	ID string
	// Repo is the project's owner/repo; "" for none.
	Repo string
	// Bucket is the pre-records bucket the item stands for: AgentQueue makes an issue record,
	// Decisions or Bosun an event record.
	Bucket string
	Title  string
	Ref    string
	Tier   string
	Prompt *Prompt
}

// itemInput is item_upsert's input as bosun writes it.
type itemInput struct {
	ID     string  `json:"id,omitempty"`
	Repo   string  `json:"repo,omitempty"`
	Ref    string  `json:"ref,omitempty"`
	Title  string  `json:"title"`
	Tier   string  `json:"tier,omitempty"`
	Kind   string  `json:"kind"`
	Prompt *Prompt `json:"prompt,omitempty"`
}

// AgentQueue is the bucket bosun's items go in.
const AgentQueue = "Agent queue"

// Decisions is the bucket bosun's events go in: what only the developer can settle (ADR 0018).
const Decisions = "Decisions for you"

// Bosun is the note-level section bosun's events that belong to no project go in (spec §4.1):
// the bucket day_read reports their items in. An upsert names it by giving neither repo nor
// bucket.
const Bosun = "Bosun"

// ErrClosed is the error of an upsert that found its record already `DONE` or `DROPPED`: the
// worklog never reopens a closed record, and day_read lists only the open ones, so the caller
// could not tell.
var ErrClosed = errors.New("the record is closed")

// UpsertItem creates the work item it as a record (item_upsert): a record that is found by its
// ref, or by its id, is updated and not created again.
func (c *Client) UpsertItem(ctx context.Context, it NewItem) error {
	in := itemInput{Repo: it.Repo, Ref: it.Ref, Title: it.Title, Tier: it.Tier, Prompt: it.Prompt, Kind: "issue"}
	if it.Ref == "" {
		in.ID = it.ID // a record with a ref takes the id its ref gives
	}
	if it.Bucket == Decisions || it.Bucket == Bosun || it.Bucket == "" {
		in.Kind = "event"
	}
	out, err := c.call(ctx, "item", in)
	if err != nil {
		return err
	}
	var v struct {
		Record struct {
			ID    string `json:"id"`
			State string `json:"state"`
		} `json:"record"`
	}
	if err := json.Unmarshal(out, &v); err != nil {
		return fmt.Errorf("worklog note item: %w", err)
	}
	if Terminal(v.Record.State) {
		return fmt.Errorf("worklog note item: %s is %s: %w", v.Record.ID, v.Record.State, ErrClosed)
	}
	if v.Record.ID != "" && v.Record.ID != it.ID {
		c.mu.Lock()
		defer c.mu.Unlock()
		if c.ids == nil {
			c.ids = map[string]string{}
		}
		c.ids[it.ID] = v.Record.ID
	}
	return nil
}

// recordID is the id of the record that the item id names: the one UpsertItem made of it, else id.
func (c *Client) recordID(id string) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if r, ok := c.ids[id]; ok {
		return r
	}
	return id
}

// Dispatch modes, as task_dispatch names them (spec §9.2).
const (
	Session = "session" // sends the item's prompt to the project's session
	Fresh   = "fresh"   // starts a new agent in the ref's own workspace
)

// Dispatch starts work on the item id in mode (`dispatch`, task_dispatch). A failed dispatch
// leaves the item as it was.
func (c *Client) Dispatch(ctx context.Context, id, mode string) error {
	return c.DispatchWith(ctx, id, mode, "")
}

// DispatchWith is Dispatch with an instruction, which the worklog adds to the prompt after the
// item's own (task_dispatch's `instruction`). A fresh dispatch of an item that has a checkout
// reuses it, once the previous worker's tab closes under the worklog's guards.
func (c *Client) DispatchWith(ctx context.Context, id, mode, instruction string) error {
	in := map[string]string{"item": c.recordID(id), "mode": mode}
	if instruction != "" {
		in["instruction"] = instruction
	}
	_, err := c.call(ctx, "dispatch", in)
	return err
}

// Transition moves the item id to state to with summary (`transition`, item_transition).
func (c *Client) Transition(ctx context.Context, id, to, summary string) error {
	_, err := c.call(ctx, "transition", map[string]string{"item": c.recordID(id), "to": to, "summary": summary})
	return err
}

// Refreshed is what bosun reads of a `refresh`'s result.
type Refreshed struct {
	Applied  int      // the changes the evidence proved and refresh wrote: a merged PR's DONE, a closed tab
	Warnings []string // one line each, as the worklog says them
}

// Refresh reconciles today's note with GitHub and rex (`refresh`, ADR 0011): merged work moves to
// DONE, a finished `fresh` dispatch's tab closes and its checkout goes. What the worklog's guards
// leave for later (a tab whose agent still works) is skipped, not an error. A day with no note is
// ErrNoNote.
func (c *Client) Refresh(ctx context.Context) (Refreshed, error) {
	out, err := c.call(ctx, "refresh", map[string]any{})
	if err != nil {
		if strings.Contains(err.Error(), noNote) {
			return Refreshed{}, fmt.Errorf("%w: %w", ErrNoNote, err)
		}
		return Refreshed{}, err
	}
	var v struct {
		Applied  []json.RawMessage `json:"applied"`
		Warnings []string          `json:"warnings"`
	}
	if err := json.Unmarshal(out, &v); err != nil {
		return Refreshed{}, fmt.Errorf("worklog note refresh: %w", err)
	}
	return Refreshed{Applied: len(v.Applied), Warnings: v.Warnings}, nil
}

func (c *Client) call(ctx context.Context, verb string, input any) ([]byte, error) {
	b, err := json.Marshal(input)
	if err != nil {
		return nil, err
	}
	args := []string{"note"}
	if c.config != "" {
		args = append(args, "--config", c.config)
	}
	out, err := c.run(ctx, append(args, verb, string(b))...)
	if err != nil {
		return nil, fmt.Errorf("worklog note %s: %w", verb, err)
	}
	return out, nil
}

// Ritual is one ritual's state, as `rituals` gives it (ADR 0019).
type Ritual struct {
	Name  string `json:"name"`
	Scope string `json:"scope"` // global, harness:<name> or project:<owner/repo>
	Due   bool   `json:"due"`
	Why   string `json:"why"` // when due, the reason the check gave
}

// Rituals is what bosun reads of `worklog note rituals`: every ritual's state, and the worklog's
// [tiers] table, since only the worklog knows which harness a tier routes to.
type Rituals struct {
	States []Ritual
	Tiers  map[string]string // a tier, or "default", to a harness's name
	// Harnesses is each harness's kind and account, by its name, which the quota pace is judged by.
	Harnesses map[string]Harness
}

// Harness is a harness's kind and the login it draws on (ADR 0020).
type Harness struct {
	Kind    string `json:"kind"`
	Account string `json:"account"`
	Pool    string `json:"pool,omitempty"` // an antigravity account's pool; "" for all
}

// Scope prefixes of a ritual, the worklog's `harness:<name>` and `project:<owner/repo>`.
const (
	scopeGlobal  = "global"
	scopeHarness = "harness:"
	scopeProject = "project:"
)

// Harness resolves a work item's tier, "" for none, to a harness's name as the worklog does:
// the tier's own entry in [tiers], else its default. "" when [tiers] routes it nowhere.
func (r Rituals) Harness(tier string) string {
	if h, ok := r.Tiers[tier]; ok {
		return h
	}
	return r.Tiers["default"]
}

// Global reports whether the ritual's scope is everything.
func (r Ritual) Global() bool { return r.Scope == scopeGlobal }

// Harness is the harness the ritual's scope names, "" when it is not a harness scope.
func (r Ritual) Harness() string {
	h, _ := strings.CutPrefix(r.Scope, scopeHarness)
	if h == r.Scope {
		return ""
	}
	return h
}

// Project is the owner/repo the ritual's scope names, "" when it is not a project scope.
func (r Ritual) Project() string {
	p, _ := strings.CutPrefix(r.Scope, scopeProject)
	if p == r.Scope {
		return ""
	}
	return p
}

// Rituals runs the worklog's ritual checks (`rituals`), which also keeps the note's Rituals
// section to match. A day with no note, which the worklog needs only when a ritual is
// configured, is ErrNoNote.
func (c *Client) Rituals(ctx context.Context) (Rituals, error) {
	out, err := c.call(ctx, "rituals", map[string]any{})
	if err != nil {
		if strings.Contains(err.Error(), noNote) {
			return Rituals{}, fmt.Errorf("%w: %w", ErrNoNote, err)
		}
		return Rituals{}, err
	}
	var v struct {
		Rituals   []Ritual           `json:"rituals"`
		Tiers     map[string]string  `json:"tiers"`
		Harnesses map[string]Harness `json:"harnesses"`
	}
	if err := json.Unmarshal(out, &v); err != nil {
		return Rituals{}, fmt.Errorf("worklog note rituals: %w", err)
	}
	return Rituals{States: v.Rituals, Tiers: v.Tiers, Harnesses: v.Harnesses}, nil
}

// Linear is the Linear source of a project, as the worklog's config declares it
// (`projects."o/r".linear`).
type Linear struct {
	Team    string  `json:"team"`              // <workspace>/<TEAM>, such as acme/ENG
	Project *string `json:"project,omitempty"` // the Linear project's name that narrows the team; nil: every project
}

// Linears reads the Linear source of each project the worklog's config declares one for
// (`projects`), by owner/repo. A project with none is not in the map.
func (c *Client) Linears(ctx context.Context) (map[string]Linear, error) {
	out, err := c.call(ctx, "projects", map[string]any{})
	if err != nil {
		return nil, err
	}
	var v struct {
		Projects []struct {
			Repo   string  `json:"repo"`
			Linear *Linear `json:"linear"`
		} `json:"projects"`
	}
	if err := json.Unmarshal(out, &v); err != nil {
		return nil, fmt.Errorf("worklog note projects: %w", err)
	}
	m := map[string]Linear{}
	for _, p := range v.Projects {
		if p.Linear != nil {
			m[p.Repo] = *p.Linear
		}
	}
	return m, nil
}
