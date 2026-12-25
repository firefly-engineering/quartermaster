// Package worklog is bosun's client of the worklog's CLI: `worklog note [--config <file>]
// <verb> [<json>]`, JSON in and out (spec §6). bosun never reads a note file itself.
package worklog

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/firefly-engineering/quartermaster/internal/claim"
	"github.com/firefly-engineering/quartermaster/internal/tracker"
)

// Runner runs the worklog executable with args and returns its standard output.
type Runner = func(ctx context.Context, args ...string) ([]byte, error)

// Client calls the worklog through run.
type Client struct {
	run    Runner
	config string // the worklog's --config file, "" for its own default
}

// New is a Client that runs the worklog through run, with its --config file when config is set.
func New(run Runner, config string) *Client { return &Client{run: run, config: config} }

// view is the part of day_read's output bosun uses: the journal's Parts by project, its
// objectives, and the open records, which are the work items (spec §4.5, §6).
type view struct {
	Note    *noteView    `json:"note"` // nil when there is no journal for today
	Records []recordView `json:"records"`
}

// noteView is the journal as day_read gives it.
type noteView struct {
	Objectives []struct {
		Objective string `json:"objective"`
		DoneWhen  string `json:"done_when"`
		State     string `json:"state"`
	} `json:"objectives"`
	Projects []projectView `json:"projects"`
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
	Batch    string `json:"batch"`
	Tier     string `json:"tier"`
	Kind     string `json:"kind"`
	Summary  string `json:"summary"`
	Phase    string `json:"phase"`
	PR       string `json:"pr"`
	Model    string `json:"model"`
	Harness  string `json:"harness"`
	Dispatch *struct {
		Pane string `json:"pane"`
		Ws   string `json:"ws"`
	} `json:"dispatch"`
	Branches []string `json:"branches"`
	Closed   string   `json:"closed"`
	Reopened string   `json:"reopened"`
}

// Watch is one open record of a project the merge pass watches: a record whose work has a PR
// to merge, or a `fresh` dispatch's checkout whose branch names it.
type Watch struct {
	ID     string
	State  string
	Branch string // the checkout's last path element, the dispatch's branch; "" for none
	PR     int    // the PR of an IN_REVIEW record's `pr`; 0 for none
	Ref    string // the record's ref; "" for none
}

// Project is what bosun reads of the records of a project, and of its section in today's
// journal when there is one.
type Project struct {
	// Branches are the names of the checkouts the project's records' `fresh` dispatch markers
	// record (`ws=` paths' last element): `issue-<N>`, a Linear identifier, a private task's id
	// or a batch's item id. Each is the branch of a dispatch (spec §9.2).
	Branches map[string]bool
	// Refs maps a branch of Branches to the ref its record carries (`owner/repo#N`,
	// `<workspace>/<TEAM>-<N>`, `beadwork:owner/repo/<task>`), for the records that have one. A
	// private child task `bw-a1b2.1` is checked out as `bw-a1b2-1`, so only the record's ref
	// says which task a branch is. The ref is not validated here.
	Refs map[string]string
	// PRs are the PRs of the project's IN_REVIEW records that carry a `pr` and a `fresh`
	// dispatch's ws (or belong to a batch that has one), by number, to the record's ref ("" for
	// none). Such a PR is bosun's whatever its branch is called. A record with a `pr` and no ws
	// (nor a fresh-dispatched batch) is not here: it is no dispatch's.
	PRs map[int]string
	// Batches are the checkout names of the project's fresh-dispatched batch records (ADR 0023),
	// mapped to their members' refs. Any branch named after a batch's checkout is bosun's.
	Batches map[string][]string
	// Watched is every record behind Branches and PRs, to say on it what became of its PR.
	Watched []Watch
	// Section reports whether today's journal has a section for the project, which is where a
	// Part goes. Without one the journal is optional: the merge is said on the records.
	Section bool
	// NextPart is the number a new Part takes: one after the highest. Meaningful with Section.
	NextPart int
}

// Project reads the records of repo and, when today's journal has a section for it, the next
// Part number. A day with no journal, or a journal with no section for repo, is no error.
func (c *Client) Project(ctx context.Context, repo string) (Project, error) {
	out, err := c.call(ctx, "read", map[string]any{})
	if err != nil {
		return Project{}, err
	}
	var v view
	if err := json.Unmarshal(out, &v); err != nil {
		return Project{}, fmt.Errorf("worklog note read: %w", err)
	}
	p := Project{
		Branches: map[string]bool{},
		Refs:     map[string]string{},
		PRs:      map[int]string{},
		Batches:  map[string][]string{},
		NextPart: 1,
	}
	if v.Note != nil {
		if i := slices.IndexFunc(v.Note.Projects, func(p projectView) bool { return p.Repo == repo }); i >= 0 {
			p.Section = true
			for _, pt := range v.Note.Projects[i].Parts {
				p.NextPart = max(p.NextPart, pt.N+1)
			}
		}
	}
	// First pass: find the fresh-dispatched checkouts of the project's batches, so each member
	// inherits its batch's dispatch proof (members carry no ws of their own, ADR 0023).
	batchWS := map[string]string{}
	for _, r := range v.Records {
		if r.Repo == repo && r.Kind == KindBatch && r.Dispatch != nil && r.Dispatch.Ws != "" {
			b := filepath.Base(r.Dispatch.Ws)
			batchWS[r.ID] = b
			p.Batches[b] = nil
		}
	}
	for _, r := range v.Records {
		if r.Repo != repo {
			continue
		}
		w := Watch{ID: r.ID, State: r.State, Ref: r.Ref}
		dispatched := false
		if r.Dispatch != nil && r.Dispatch.Ws != "" {
			dispatched = true
			w.Branch = filepath.Base(r.Dispatch.Ws)
			p.Branches[w.Branch] = true
			if r.Ref != "" {
				p.Refs[w.Branch] = r.Ref
			}
		} else if b := batchWS[r.Batch]; b != "" {
			dispatched = true
			if r.Ref != "" {
				p.Batches[b] = append(p.Batches[b], r.Ref)
				if br := RefBranch(r.Ref, repo); br != "" {
					w.Branch = br
					p.Branches[br] = true
					if p.Refs[br] == "" {
						p.Refs[br] = r.Ref
					}
				}
			}
		}
		// A `pr` finds a PR, it is no proof bosun started it: only a record that a `fresh` dispatch
		// marked (a ws, or a member of a batch that has one) is bosun's, so a hand-opened PR's
		// record watches nothing (ADR 0016).
		if r.State == "IN_REVIEW" && dispatched {
			if n, ok := PRNumber(r.PR, repo); ok {
				w.PR = n
				p.PRs[n] = r.Ref
			}
		}
		if w.Branch != "" || w.PR != 0 {
			p.Watched = append(p.Watched, w)
		}
	}
	return p, nil
}

// RefBranch is the dispatch branch name for rawRef in repo (spec §9.2): `issue-<N>`, a Linear
// issue's lowercased identifier (`eng-412`), or a private task's lowercased id (`bw-a1b2`).
// Returns "" for a ref that does not belong to repo or fails to parse.
func RefBranch(rawRef, repo string) string {
	ref, err := tracker.ParseRef(rawRef, "")
	if err != nil {
		return ""
	}
	switch {
	case ref.Beadwork():
		if !strings.EqualFold(ref.Repo, repo) {
			return ""
		}
		return tracker.TaskName(ref.Task)
	case ref.Linear():
		return strings.ToLower(ref.Team) + "-" + strconv.Itoa(ref.N)
	case strings.EqualFold(ref.Repo, repo):
		return "issue-" + strconv.Itoa(ref.N)
	}
	return ""
}

// PRNumber is the number of the PR of repo that pr names, a record's `pr`: a URL
// (`https://github.com/owner/repo/pull/N`) or `owner/repo#N`. ok is false for any other text,
// and for a PR of another repo.
func PRNumber(pr, repo string) (int, bool) {
	pr = strings.TrimSpace(pr)
	var path string
	if r, num, ok := strings.Cut(pr, "#"); ok {
		path = r + "/pull/" + num
	} else if u, err := url.Parse(pr); err == nil && u.Host != "" {
		path = strings.Trim(u.Path, "/")
	}
	got, num, ok := strings.Cut(path, "/pull/")
	if !ok || !strings.EqualFold(got, repo) {
		return 0, false
	}
	n, err := strconv.Atoi(num)
	return n, err == nil && n > 0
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

// Terminal reports whether state, a work item's state as day_read names it, is DONE or DROPPED.
func Terminal(state string) bool { return state == "DONE" || state == "DROPPED" }

// Objective is one row of the objectives table.
type Objective struct {
	Text  string // the objective and its done-condition, as written
	State string // TODO, IN_PROGRESS, IN_REVIEW, WAITING, DONE or DROPPED
}

// Kinds of record, as the worklog names them (spec §4.5). bosun writes these four.
const (
	KindIssue = "issue" // work on an issue, dispatched to an agent
	KindBatch = "batch" // several issues dispatched to one agent (ADR 0023), written by UpsertBatch
	// KindTriage is an issue awaiting triage, which refresh writes and the triage pass dispatches.
	KindTriage = "triage"
	KindEvent  = "event" // something only the developer can settle (ADR 0018)
)

// Item is a work item: a record (spec §4.5), as day_read and record_read give it.
type Item struct {
	Repo  string // the project it is in, owner/repo; "" for none, as a bosun event of no project
	Kind  string // issue, batch, decision, triage, action, ritual, event or send
	ID    string // the record's id
	Title string
	State string // TODO, IN_PROGRESS, IN_REVIEW, WAITING, DONE or DROPPED
	Ref   string // the issue or PR it is about, owner/repo#N or <workspace>/<TEAM>-<N>; "" for none
	Batch string // the id of the batch it is a member of, "" for none
	Tier  string
	// Model and Harness are the channel the record's last worker ran on, "" for none, which a
	// dispatch again reuses while it can (ADR 0024).
	Model   string
	Harness string
	// Summary is the evidence or reason of its last transition.
	Summary string
	// Phase is how far its worker's run has got, "" with no run (ADR 0028): what says why a
	// WAITING record waits.
	Phase string
	Pane  string // its dispatch marker's pane, "" for none
	Ws    string // its dispatch marker's checkout: the item has a live `fresh` dispatch while this is set
	// Branches are the branches the publisher pushed for the record's run, bottom of the stack
	// first and space-separated (a git ref name holds no space, and Item stays comparable);
	// empty for a run whose worker pushes itself.
	Branches string
	Closed   string // the day it finished, YYYY-MM-DD, "" for an open one
	Reopened string // the tracker's reopening bosun last reopened it for, RFC 3339, "" for none
}

// Marked reports whether the item carries a dispatch marker, of a session or a fresh dispatch.
func (i Item) Marked() bool { return i.Pane != "" || i.Ws != "" }

// Claimed reports whether the item's record is past TODO: an agent works it, it waits in review
// or on someone, or it is finished. A TODO record is the backlog (ADR 0021).
func (i Item) Claimed() bool { return i.State != "TODO" }

// Day is what bosun reads of the open records and today's journal for the dispatch pass. The
// journal is optional: with none, Objectives and Parts are empty.
type Day struct {
	Objectives []Objective
	Items      []Item // every open record, whatever the day it was made: day_read lists no closed one
	Parts      []Part // every Part of every project, as written: a Part bosun wrote reads back whole
}

// Day reads the open records and, when today's journal exists, its objectives and Parts
// (`read`). The records are the work (ADR 0021): a day whose journal is not open (day_open has
// not run) has its records and no Objectives or Parts, and is no error.
func (c *Client) Day(ctx context.Context) (Day, error) {
	out, err := c.call(ctx, "read", map[string]any{})
	if err != nil {
		return Day{}, err
	}
	var v view
	if err := json.Unmarshal(out, &v); err != nil {
		return Day{}, fmt.Errorf("worklog note read: %w", err)
	}
	var d Day
	if v.Note != nil {
		for _, o := range v.Note.Objectives {
			d.Objectives = append(d.Objectives, Objective{Text: o.Objective + " " + o.DoneWhen, State: o.State})
		}
		for _, p := range v.Note.Projects {
			for _, pt := range p.Parts {
				d.Parts = append(d.Parts, Part{Repo: p.Repo, N: pt.N, Kind: pt.Kind, Title: pt.Title, Icon: pt.Icon, Body: pt.Body})
			}
		}
	}
	for _, r := range v.Records {
		d.Items = append(d.Items, r.item())
	}
	return d, nil
}

// item is r as bosun's Item.
func (r recordView) item() Item {
	i := Item{Repo: r.Repo, Kind: r.Kind, ID: r.ID, Title: r.Title, State: r.State, Ref: r.Ref, Batch: r.Batch, Tier: r.Tier, Model: r.Model, Harness: r.Harness,
		Summary: r.Summary, Phase: r.Phase, Branches: strings.Join(r.Branches, " "), Closed: r.Closed, Reopened: r.Reopened}
	if r.Dispatch != nil {
		i.Pane, i.Ws = r.Dispatch.Pane, r.Dispatch.Ws
	}
	return i
}

// Record reads one record by id or by ref, in whatever state (`record`, record_read): day_read
// lists the open ones only, so this is how bosun sees a closed record. ok is false when there is
// none.
func (c *Client) Record(ctx context.Context, by RecordBy) (it Item, ok bool, err error) {
	out, err := c.call(ctx, "record", by)
	if err != nil {
		return Item{}, false, err
	}
	var v struct {
		Record *recordView `json:"record"`
	}
	if err := json.Unmarshal(out, &v); err != nil {
		return Item{}, false, fmt.Errorf("worklog note record: %w", err)
	}
	if v.Record == nil {
		return Item{}, false, nil
	}
	return v.Record.item(), true, nil
}

// RecordBy names the record to read: by its id, or by the ref of its issue. Give one.
type RecordBy struct {
	ID  string `json:"id,omitempty"`
	Ref string `json:"ref,omitempty"`
}

// Prompt is a work item's prompt block, which a session dispatch sends.
type Prompt struct {
	To   string `json:"to"`   // the project whose session it goes to, owner/repo
	Text string `json:"text"` // the self-contained prompt
}

// NewItem is a work item to create (`item`, item_upsert), a record (spec §4.5), in TODO.
type NewItem struct {
	// ID is the record's id, needed for a record with no Ref. A record with a Ref takes the id
	// the worklog derives from it, which UpsertItem returns.
	ID string
	// Repo is the project's owner/repo; "" for none.
	Repo string
	// Kind is KindIssue, KindEvent or KindTriage.
	Kind   string
	Title  string
	Ref    string
	Tier   string
	Route  string // the next skill, as `/triage`; "" keeps the record's
	Prompt *Prompt
	// Reopen brings a DONE triage or issue record back to TODO before the rest is written.
	Reopen bool
	// Unattended says the reopen is bosun's, and Reopened when the issue was reopened on its
	// tracker, RFC 3339, "" for a triage record.
	Unattended bool
	Reopened   string
}

// itemInput is item_upsert's input as bosun writes it.
type itemInput struct {
	ID     string  `json:"id,omitempty"`
	Repo   string  `json:"repo,omitempty"`
	Ref    string  `json:"ref,omitempty"`
	Title  string  `json:"title"`
	Tier   string  `json:"tier,omitempty"`
	Kind   string  `json:"kind"`
	Route  string  `json:"route,omitempty"`
	Prompt *Prompt `json:"prompt,omitempty"`
	Reopen bool    `json:"reopen,omitempty"`

	Unattended bool   `json:"unattended,omitempty"`
	Reopened   string `json:"reopened,omitempty"`
}

// UpsertItem creates the work item it as a record (item_upsert), or updates the one that its
// ref, or else its id, names: a record is never made twice. It returns the record as written,
// whose id is the one to dispatch and transition by: a ref's, which differs from it.ID.
func (c *Client) UpsertItem(ctx context.Context, it NewItem) (Item, error) {
	in := itemInput{Repo: it.Repo, Ref: it.Ref, Title: it.Title, Tier: it.Tier, Prompt: it.Prompt, Kind: it.Kind,
		Route: it.Route, Reopen: it.Reopen, Unattended: it.Unattended, Reopened: it.Reopened}
	if it.Ref == "" {
		in.ID = it.ID // a record with a ref takes the id its ref gives
	}
	out, err := c.call(ctx, "item", in)
	if err != nil {
		return Item{}, err
	}
	var v struct {
		Record recordView `json:"record"`
	}
	if err := json.Unmarshal(out, &v); err != nil {
		return Item{}, fmt.Errorf("worklog note item: %w", err)
	}
	return v.Record.item(), nil
}

// NewBatch is a batch to write whole (`batch`, batch_upsert): a record of kind KindBatch with no
// ref, and its members, the records that get `batch` set to its ID (ADR 0023).
type NewBatch struct {
	ID      string   `json:"id"`
	Repo    string   `json:"repo"`
	Title   string   `json:"title"`
	Tier    string   `json:"tier,omitempty"`
	Prompt  string   `json:"prompt"`
	Members []string `json:"members"` // record ids, as UpsertItem returns them
}

// UpsertBatch writes the batch b and its members in one write, and returns the batch's record;
// Dispatch with its id then claims it and every member. It is ErrClaimed when a member, or the
// batch, is claimed or finished; nothing is written then.
func (c *Client) UpsertBatch(ctx context.Context, b NewBatch) (Item, error) {
	out, err := c.call(ctx, "batch", b)
	if err != nil {
		return Item{}, asClaimed(err)
	}
	var v struct {
		Record recordView `json:"record"`
	}
	if err := json.Unmarshal(out, &v); err != nil {
		return Item{}, fmt.Errorf("worklog note batch: %w", err)
	}
	return v.Record.item(), nil
}

// Dispatch modes, as task_dispatch names them (spec §9.2).
const (
	Session = "session" // sends the item's prompt to the project's session
	Fresh   = "fresh"   // starts a new agent in the ref's own workspace
)

// ErrClaimed is the error of a dispatch, or a batch, the worklog refused because a record is claimed or
// finished (IN_PROGRESS, DONE or DROPPED): someone else has the work, which is no failure of
// bosun's (ADR 0021).
var ErrClaimed = errors.New(claim.Refused)

// Dispatch starts work on the item id in mode (`dispatch`, task_dispatch). A failed dispatch
// leaves the item as it was. Every dispatch of bosun's is unattended: a session send never types
// into an agent the developer started. A batch's members are claimed with it, and one that someone else
// has refuses the dispatch, as ErrClaimed.
func (c *Client) Dispatch(ctx context.Context, id, mode string) error {
	return c.DispatchWith(ctx, id, mode, "")
}

// DispatchWith is Dispatch with an instruction, which the worklog adds to the prompt after the
// item's own (task_dispatch's `instruction`). A fresh dispatch of an item that has a checkout
// reuses it, once the previous worker's tab closes under the worklog's guards.
func (c *Client) DispatchWith(ctx context.Context, id, mode, instruction string) error {
	in := map[string]any{"item": id, "mode": mode, "unattended": true}
	if instruction != "" {
		in["instruction"] = instruction
	}
	_, err := c.call(ctx, "dispatch", in)
	return asClaimed(err)
}

// asClaimed is err as ErrClaimed when it is the worklog's refusal of a claimed record, else err.
func asClaimed(err error) error {
	if err != nil && strings.Contains(err.Error(), claim.Refused) {
		return claimed{err}
	}
	return err
}

// claimed is a refusal's error, as the worklog says it, which is ErrClaimed.
type claimed struct{ error }

func (e claimed) Is(target error) bool { return target == ErrClaimed }
func (e claimed) Unwrap() error        { return e.error }

// OpenWorkspace opens the rex workspace of project repo when it has none (`workspace`,
// workspace_open), and reports whether it did.
func (c *Client) OpenWorkspace(ctx context.Context, repo string) (bool, error) {
	out, err := c.call(ctx, "workspace", map[string]string{"repo": repo})
	if err != nil {
		return false, err
	}
	var v struct {
		Opened bool `json:"opened"`
	}
	if err := json.Unmarshal(out, &v); err != nil {
		return false, fmt.Errorf("worklog note workspace: %w", err)
	}
	return v.Opened, nil
}

// Transition moves the item id to state to with summary (`transition`, item_transition).
func (c *Client) Transition(ctx context.Context, id, to, summary string) error {
	_, err := c.call(ctx, "transition", map[string]string{"item": id, "to": to, "summary": summary})
	return err
}

// Held is one sandboxed run whose publish `refresh` held for the signing agent.
type Held struct {
	Item   string `json:"item"`
	Reason string `json:"reason"`
}

// Refreshed is what bosun reads of a `refresh`'s result.
type Refreshed struct {
	Applied  int      // the changes the evidence proved and refresh wrote: a merged PR's DONE, a closed tab
	Held     []Held   // the sandboxed runs whose publish refresh held, and why
	Warnings []string // one line each, as the worklog says them
}

// Refresh reconciles the records with GitHub, Linear and rex (`refresh`, ADR 0011): merged work
// moves to DONE, a finished `fresh` dispatch's tab closes and its checkout goes. What the
// worklog's guards leave for later (a tab whose agent still works) is skipped, not an error. It
// needs no journal.
func (c *Client) Refresh(ctx context.Context) (Refreshed, error) {
	out, err := c.call(ctx, "refresh", map[string]any{})
	if err != nil {
		return Refreshed{}, err
	}
	var v struct {
		Applied  []json.RawMessage `json:"applied"`
		Held     []Held            `json:"held"`
		Warnings []string          `json:"warnings"`
	}
	if err := json.Unmarshal(out, &v); err != nil {
		return Refreshed{}, fmt.Errorf("worklog note refresh: %w", err)
	}
	return Refreshed{Applied: len(v.Applied), Held: v.Held, Warnings: v.Warnings}, nil
}

func (c *Client) call(ctx context.Context, verb string, input any) ([]byte, error) {
	b, err := json.Marshal(input)
	if err != nil {
		return nil, err
	}
	args := []string{"note", "--no-wake"} // bosun's own calls wake no bosun
	if c.config != "" {
		args = append(args, "--config", c.config)
	}
	out, err := c.run(ctx, append(args, verb, string(b))...)
	if err != nil {
		return nil, fmt.Errorf("worklog note %s: %w", verb, err)
	}
	return out, nil
}

// Reports are the hashes of the sandboxed runs' report files that no record has applied, by
// record id (`worklog reports`). It reads local state only.
func (c *Client) Reports(ctx context.Context) (map[string]string, error) {
	args := []string{"reports"}
	if c.config != "" {
		args = append(args, "--config", c.config)
	}
	out, err := c.run(ctx, args...)
	if err != nil {
		return nil, fmt.Errorf("worklog reports: %w", err)
	}
	var v struct {
		Reports map[string]string `json:"reports"`
	}
	if err := json.Unmarshal(out, &v); err != nil {
		return nil, fmt.Errorf("worklog reports: %w", err)
	}
	return v.Reports, nil
}

// Preflight is one harness's answer to [Client.Preflight], one line each: what its sandboxed
// launch lacks, and what may get it refused.
type Preflight struct {
	Failures []string `json:"failures"`
	Warnings []string `json:"warnings"`
}

// Preflight is what each harness's sandboxed launch lacks on the worklog's PATH, which is
// bosun's (`preflight`): every configured harness by name.
func (c *Client) Preflight(ctx context.Context) (map[string]Preflight, error) {
	out, err := c.call(ctx, "preflight", map[string]any{})
	if err != nil {
		return nil, err
	}
	var v struct {
		Harnesses []struct {
			Harness string `json:"harness"`
			Preflight
		} `json:"harnesses"`
	}
	if err := json.Unmarshal(out, &v); err != nil {
		return nil, fmt.Errorf("worklog note preflight: %w", err)
	}
	hm := make(map[string]Preflight, len(v.Harnesses))
	for _, h := range v.Harnesses {
		hm[h.Harness] = h.Preflight
	}
	return hm, nil
}

// Ritual is one ritual's state, as `rituals` gives it (ADR 0019).
type Ritual struct {
	Name  string `json:"name"`
	Scope string `json:"scope"` // global, harness:<name> or project:<owner/repo>
	Due   bool   `json:"due"`
	Why   string `json:"why"` // when due, the reason the check gave
}

// Rituals is what bosun reads of `worklog note rituals`: every ritual's state, and the worklog's
// models, channels and tier minimums (ADR 0024), since only the worklog knows which models a tier
// accepts and which quotas their channels draw on.
type Rituals struct {
	States []Ritual
	// Models are the models weakest first: the order is each one's rank.
	Models []Model
	// TierMinimum is a tier, or "default", to the weakest model that may run it.
	TierMinimum map[string]string
	// Harnesses is each harness's kind and account, by its name, which the quota pace is judged by.
	Harnesses map[string]Harness
}

// Model is a model with its channels, in config order (ADR 0024).
type Model struct {
	Name     string    `json:"name"`
	Channels []Channel `json:"channels"`
}

// Channel is one way to run a model: a harness and the quota it draws on.
type Channel struct {
	Harness string `json:"harness"`
	Quota   Quota  `json:"quota"`
}

// Quota is an account's pool of usage windows, as a channel names it.
type Quota struct {
	Account string `json:"account"`
	Pool    string `json:"pool,omitempty"` // an antigravity account's pool; "" for all
}

// Harness is a harness's kind and the login it draws on (ADR 0020).
type Harness struct {
	Kind    string `json:"kind"`
	Account string `json:"account"`
}

// Scope prefixes of a ritual, the worklog's `harness:<name>` and `project:<owner/repo>`.
const (
	scopeGlobal  = "global"
	scopeHarness = "harness:"
	scopeProject = "project:"
)

// Qualifying is the models that may run work of tier, "" for none, weakest first, as the worklog
// resolves them: the tier's own minimum in [tier_minimum], else the default, and every model
// ranked at or above it. Nil when the minimum names no model.
func (r Rituals) Qualifying(tier string) []Model {
	min, ok := r.TierMinimum[tier]
	if !ok {
		min = r.TierMinimum["default"]
	}
	for i, m := range r.Models {
		if m.Name == min {
			return r.Models[i:]
		}
	}
	return nil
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

// Rituals runs the worklog's ritual checks (`rituals`), which also keeps the `ritual-<name>`
// records to match. It needs no journal.
func (c *Client) Rituals(ctx context.Context) (Rituals, error) {
	out, err := c.call(ctx, "rituals", map[string]any{})
	if err != nil {
		return Rituals{}, err
	}
	var v struct {
		Rituals     []Ritual           `json:"rituals"`
		Models      []Model            `json:"models"`
		TierMinimum map[string]string  `json:"tier_minimum"`
		Harnesses   map[string]Harness `json:"harnesses"`
	}
	if err := json.Unmarshal(out, &v); err != nil {
		return Rituals{}, fmt.Errorf("worklog note rituals: %w", err)
	}
	return Rituals{States: v.Rituals, Models: v.Models, TierMinimum: v.TierMinimum, Harnesses: v.Harnesses}, nil
}

// Linear is the Linear source of a project, as the worklog's config declares it
// (`projects."o/r".linear`).
type Linear struct {
	Team    string  `json:"team"`              // <workspace>/<TEAM>, such as acme/ENG
	Project *string `json:"project,omitempty"` // the Linear project's name that narrows the team; nil: every project
}

// ProjectInfo is one configured project's (or `<owner>/*` owner table's) Linear source and
// effective allowed accounts, as `worklog note projects` returns them.
type ProjectInfo struct {
	Linear   *Linear
	Accounts []string // effective perimeter; nil when omitted (older worklog)
}

// ProjectConfigs is what `worklog note projects` returns: each declared project and `<owner>/*`
// owner table, plus the default non-reserved accounts for any project not listed and each
// configured account's harness kind.
type ProjectConfigs struct {
	DefaultAccounts []string               // non-reserved accounts; nil when omitted (older worklog)
	AccountKinds    map[string]string      // account name to harness kind; nil when omitted (older worklog)
	Repos           map[string]ProjectInfo // by owner/repo
	Wildcards       map[string]ProjectInfo // by owner, from `<owner>/*`
	FollowupLabel   string                 // the label of filed follow-ups; "" from an older worklog
}

// LinearFor returns the effective Linear mapping of repo: its explicit entry, else its owner's
// `<owner>/*` entry.
func (p ProjectConfigs) LinearFor(repo string) (Linear, bool) {
	if r, ok := lookupFold(p.Repos, repo); ok && r.Linear != nil {
		return *r.Linear, true
	}
	if owner, _, ok := strings.Cut(repo, "/"); ok {
		if w, ok := lookupFold(p.Wildcards, owner); ok && w.Linear != nil {
			return *w.Linear, true
		}
	}
	return Linear{}, false
}

// AccountsFor returns the effective perimeter of repo: its explicit entry's accounts, else its
// owner's `<owner>/*` accounts, else DefaultAccounts. Nil when the worklog omitted accounts.
func (p ProjectConfigs) AccountsFor(repo string) []string {
	if r, ok := lookupFold(p.Repos, repo); ok && r.Accounts != nil {
		return r.Accounts
	}
	if owner, _, ok := strings.Cut(repo, "/"); ok {
		if w, ok := lookupFold(p.Wildcards, owner); ok && w.Accounts != nil {
			return w.Accounts
		}
	}
	return p.DefaultAccounts
}

func lookupFold(m map[string]ProjectInfo, key string) (ProjectInfo, bool) {
	if v, ok := m[key]; ok {
		return v, true
	}
	for _, k := range slices.Sorted(maps.Keys(m)) {
		if strings.EqualFold(k, key) {
			return m[k], true
		}
	}
	return ProjectInfo{}, false
}

// Projects reads each declared project's (and `<owner>/*` table's) Linear source and effective
// perimeter, and the default non-reserved accounts (`projects`).
func (c *Client) Projects(ctx context.Context) (ProjectConfigs, error) {
	out, err := c.call(ctx, "projects", map[string]any{})
	if err != nil {
		return ProjectConfigs{}, err
	}
	var v struct {
		DefaultAccounts []string          `json:"default_accounts"`
		AccountKinds    map[string]string `json:"account_kinds"`
		Projects        []struct {
			Repo     string   `json:"repo"`
			Linear   *Linear  `json:"linear"`
			Accounts []string `json:"accounts"`
		} `json:"projects"`
		FollowupLabel string `json:"followup_label"`
	}
	if err := json.Unmarshal(out, &v); err != nil {
		return ProjectConfigs{}, fmt.Errorf("worklog note projects: %w", err)
	}
	pcs := ProjectConfigs{
		DefaultAccounts: v.DefaultAccounts,
		AccountKinds:    v.AccountKinds,
		Repos:           map[string]ProjectInfo{},
		Wildcards:       map[string]ProjectInfo{},
		FollowupLabel:   v.FollowupLabel,
	}
	for _, p := range v.Projects {
		info := ProjectInfo{Linear: p.Linear, Accounts: p.Accounts}
		if owner, star, ok := strings.Cut(p.Repo, "/"); ok && star == "*" {
			pcs.Wildcards[owner] = info
		} else {
			pcs.Repos[p.Repo] = info
		}
	}
	return pcs, nil
}
