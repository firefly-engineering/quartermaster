// Package worklog is bosun's client of the worklog's CLI: `worklog note [--config <file>]
// <verb> [<json>]` (`read`, `record`, `part`, `item`, `batch`, `dispatch`, `workspace`,
// `transition`), JSON in and out (spec §6), and `worklog reports`, `worklog renew` and `worklog environment tend`. bosun never reads a note file itself.
//
// It reads a project's watched PRs and dispatch branches (from the records) and next Part number
// (when the journal has its section), today's objectives and the open records, and one record by
// id or ref in any state (each is internal/vocab's Record); and it writes a Part or a record,
// dispatches one ([ErrClaimed] when refused as claimed), or moves one. A write returns the record
// as the worklog wrote it.
package worklog

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/firefly-engineering/quartermaster/internal/identity"
	"github.com/firefly-engineering/quartermaster/internal/tracker"
	"github.com/firefly-engineering/quartermaster/internal/vocab"
)

// Runner runs the worklog executable with args and returns its standard output.
type Runner = func(ctx context.Context, args ...string) ([]byte, error)

// Client calls the worklog through run.
type Client struct {
	run    Runner
	config string // the worklog's --config file, "" for its own default
	warn   func(item, line string)
}

// New is a Client that runs the worklog through run, with its --config file when config is set.
func New(run Runner, config string) *Client { return &Client{run: run, config: config} }

// WithWarnings is c with warn told each warning of a dispatch that started, and the item it is of.
func (c *Client) WithWarnings(warn func(item, line string)) *Client {
	out := *c
	out.warn = warn
	return &out
}

// view is the part of day_read's output bosun uses: the journal's Parts by project, its
// objectives, and the open records, which are the work items (spec §4.5, §6).
type view struct {
	Note    *noteView `json:"note"` // nil when there is no journal for today
	Records []Item    `json:"records"`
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

// Watch is one open record of a project the merge pass watches: a record whose work has a PR
// to merge, or a `fresh` dispatch's checkout whose branch names it.
type Watch struct {
	ID     string
	State  string
	Branch string // the branch of its checkout (vocab.CheckoutBranch); "" for none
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
		if ws := r.Marker().Ws; r.Repo == repo && r.Kind == vocab.KindBatch && ws != "" {
			b := vocab.CheckoutBranch(ws)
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
		if ws := r.Marker().Ws; ws != "" {
			dispatched = true
			w.Branch = vocab.CheckoutBranch(ws)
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
		if r.State == vocab.InReview && dispatched {
			if n, ok := vocab.PRNumber(r.PR, repo); ok {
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

// RefBranch is the dispatch branch name (vocab.Branch) for rawRef in repo. Returns "" for a ref
// that does not belong to repo or fails to parse; a Linear or a Jira ref names no repo.
func RefBranch(rawRef, repo string) string {
	ref, err := tracker.ParseRef(rawRef, "")
	if err != nil || ref.Repo != "" && !strings.EqualFold(ref.Repo, repo) {
		return ""
	}
	return vocab.Branch(ref)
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

// Objective is one row of the objectives table.
type Objective struct {
	Text  string // the objective and its done-condition, as written
	State string // one of vocab's states
}

// Item is a work item: a record (spec §4.5), as the worklog's verbs print it. It is the worklog's
// own type, so what bosun reads of a record is what the worklog wrote of it.
type Item = vocab.Record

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
	d.Items = v.Records
	return d, nil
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
		Record *Item `json:"record"`
	}
	if err := json.Unmarshal(out, &v); err != nil {
		return Item{}, false, fmt.Errorf("worklog note record: %w", err)
	}
	if v.Record == nil {
		return Item{}, false, nil
	}
	return *v.Record, true, nil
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
	// Kind is vocab.KindIssue, vocab.KindEvent or vocab.KindTriage.
	Kind   vocab.Kind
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
	ID     string     `json:"id,omitempty"`
	Repo   string     `json:"repo,omitempty"`
	Ref    string     `json:"ref,omitempty"`
	Title  string     `json:"title"`
	Tier   string     `json:"tier,omitempty"`
	Kind   vocab.Kind `json:"kind"`
	Route  string     `json:"route,omitempty"`
	Prompt *Prompt    `json:"prompt,omitempty"`
	Reopen bool       `json:"reopen,omitempty"`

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
		Record Item `json:"record"`
	}
	if err := json.Unmarshal(out, &v); err != nil {
		return Item{}, fmt.Errorf("worklog note item: %w", err)
	}
	return v.Record, nil
}

// NewBatch is a batch to write whole (`batch`, batch_upsert): a record of kind vocab.KindBatch
// with no ref, and its members, the records that get `batch` set to its ID (ADR 0023).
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
		Record Item `json:"record"`
	}
	if err := json.Unmarshal(out, &v); err != nil {
		return Item{}, fmt.Errorf("worklog note batch: %w", err)
	}
	return v.Record, nil
}

// Dispatch modes, as task_dispatch names them (spec §9.2).
const (
	Session = "session" // sends the item's prompt to the project's session
	Fresh   = "fresh"   // starts a new agent in the ref's own workspace
)

// ErrClaimed is the error of a dispatch, or a batch, the worklog refused because a record is claimed or
// finished (IN_PROGRESS, DONE or DROPPED): someone else has the work, which is no failure of
// bosun's (ADR 0021).
var ErrClaimed = errors.New(vocab.Refused)

// ErrFull is the error of a fresh dispatch the worklog refused because the environment its project's
// runs work in is at its cap (ADR 0032): the work waits for a place, which is no failure.
var ErrFull = errors.New(vocab.EnvironmentFull)

// ErrNotReady is the error of a dispatch the worklog refused because the environment its project's
// runs work in must be prepared for the project first (ADR 0032): the work waits for the tick's upkeep, or
// for the developer to run the command the error names, which is no failure.
var ErrNotReady = errors.New(vocab.EnvironmentNotReady)

// ErrBusy is the error of a fresh dispatch the worklog refused because each machine of its project's
// pool that could take the run is at its cap or does not answer (ADR 0033): the work waits, which is
// no failure. A run that no machine of the pool could ever take is one.
var ErrBusy = errors.New(vocab.MachinesBusy)

// ErrHomeBusy is the ErrBusy of a record with a checkout left, which waits for the machine that has it
// alone: other work may still find one free. It is ErrBusy too.
var ErrHomeBusy = errors.New(vocab.CheckoutMachineBusy)

// ErrRunning is the error of a dispatch the worklog refused because an agent before it is working or blocked
// in the item's checkout: the work waits for that one, which is no failure.
var ErrRunning = errors.New(vocab.WorkerRunning)

// Dispatch starts work on the item id in mode (`dispatch`, task_dispatch). A failed dispatch
// leaves the item as it was. Every dispatch of bosun's is unattended: a session send never types
// into an agent the developer started. A batch's members are claimed with it, and one that someone else
// has refuses the dispatch, as ErrClaimed; an environment at its cap refuses a fresh one, as ErrFull,
// one not prepared for the project, as ErrNotReady, and a pool with no machine free, as ErrBusy. An agent still at work on the item refuses it, as ErrRunning.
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
	out, err := c.call(ctx, "dispatch", in)
	if err != nil && strings.Contains(err.Error(), vocab.EnvironmentFull) {
		return full{err}
	}
	if err != nil && strings.Contains(err.Error(), vocab.EnvironmentNotReady) {
		return notReady{err}
	}
	if err != nil && strings.Contains(err.Error(), vocab.WorkerRunning) {
		return running{err}
	}
	if err != nil && strings.Contains(err.Error(), vocab.MachinesBusy) {
		return busy{error: err}
	}
	if err != nil && strings.Contains(err.Error(), vocab.CheckoutMachineBusy) {
		return busy{error: err, home: true}
	}
	if err == nil && c.warn != nil {
		var v struct {
			Warnings []string `json:"warnings"`
		}
		_ = json.Unmarshal(out, &v) // the agent has started: an answer that does not read is no failure
		for _, w := range v.Warnings {
			c.warn(id, w)
		}
	}
	return asClaimed(err)
}

// asClaimed is err as ErrClaimed when it is the worklog's refusal of a claimed record, else err.
func asClaimed(err error) error {
	if err != nil && strings.Contains(err.Error(), vocab.Refused) {
		return claimed{err}
	}
	return err
}

// claimed is a refusal's error, as the worklog says it, which is ErrClaimed.
type claimed struct{ error }

func (e claimed) Is(target error) bool { return target == ErrClaimed }
func (e claimed) Unwrap() error        { return e.error }

// full is the refusal of an environment at its cap, as the worklog says it, which is ErrFull.
type full struct{ error }

func (e full) Is(target error) bool { return target == ErrFull }
func (e full) Unwrap() error        { return e.error }

// notReady is the refusal of an environment not prepared for the project, as the worklog says it,
// which is ErrNotReady.
type notReady struct{ error }

func (e notReady) Is(target error) bool { return target == ErrNotReady }
func (e notReady) Unwrap() error        { return e.error }

// running is the refusal of an item whose agent is still at work, as the worklog says it, which is
// ErrRunning.
type running struct{ error }

func (e running) Is(target error) bool { return target == ErrRunning }
func (e running) Unwrap() error        { return e.error }

// busy is the refusal of a pool with no machine free, as the worklog says it, which is ErrBusy, and
// ErrHomeBusy when the machine with the record's checkout is the only one it may go to.
type busy struct {
	error
	home bool
}

func (e busy) Is(target error) bool { return target == ErrBusy || e.home && target == ErrHomeBusy }
func (e busy) Unwrap() error        { return e.error }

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

// Transition moves the item id to state to with summary (`transition`, item_transition), and
// returns the record as written: the worklog, not the caller, knows what else the move changes.
func (c *Client) Transition(ctx context.Context, id, to, summary string) (Item, error) {
	out, err := c.call(ctx, "transition", map[string]string{"item": id, "to": to, "summary": summary})
	if err != nil {
		return Item{}, err
	}
	var v struct {
		Item Item `json:"item"`
	}
	if err := json.Unmarshal(out, &v); err != nil {
		return Item{}, fmt.Errorf("worklog note transition: %w", err)
	}
	return v.Item, nil
}

// Held is one sandboxed run whose publish `refresh` held for the signing agent.
type Held struct {
	Item    string `json:"item"`
	Repo    string `json:"repo"`    // its project, "" for none
	Reason  string `json:"reason"`  // the signing agent's own line
	Why     string `json:"why"`     // the same in plain words
	Since   string `json:"since"`   // when the hold began, as the worklog writes a local time
	Overdue bool   `json:"overdue"` // it has lasted so long that it is the developer's to resolve
}

// Wait is one sandboxed run whose rework, response or rebase, which `refresh` starts, waits for its
// environment to be prepared for the project.
type Wait struct {
	Item        string `json:"item"`
	Repo        string `json:"repo"`
	Environment string `json:"environment"` // the one the run was claimed in
	Machine     string `json:"machine"`     // what to prepare instead, a machine that is not the worklog's; "" for none
	Reason      string `json:"reason"`      // the refusal, as a dispatch's
}

// Started is one sandboxed run whose agent for a rework, a response or a rebase `refresh` started, which
// proves that its environment is prepared for the project.
type Started struct {
	Item        string `json:"item"`
	Repo        string `json:"repo"`
	Environment string `json:"environment"` // the one the run was claimed in
	Machine     string `json:"machine"`     // the one it was claimed on, by its name; "" for none configured, or its bare host
}

// KeptTab is one DONE or DROPPED record whose tab `refresh` could not close because its agent is
// working or blocked, once that has lasted longer than the configured time.
type KeptTab struct {
	Item   string    `json:"item"`
	Reason string    `json:"reason"`
	Since  time.Time `json:"since"`
}

// Unanswered is another machine whose rex server did not answer `refresh`, which left its records alone.
type Unanswered struct {
	Machine string   `json:"machine"`
	Reason  string   `json:"reason"`
	Items   []string `json:"items"` // the records it has something of
}

// Refreshed is what bosun reads of a `refresh`'s result.
type Refreshed struct {
	Applied  int       // the changes the evidence proved and refresh wrote: a merged PR's DONE, a closed tab
	Held     []Held    // the sandboxed runs whose publish refresh held, and why
	Waits    []Wait    // the runs whose next agent waits for its environment to be prepared
	Started  []Started // the runs whose next agent refresh started, and where
	KeptTabs []KeptTab // finished records whose tabs stayed open past the configured time
	// Unanswered is the machines refresh could not ask, whose records it left as they were.
	Unanswered []Unanswered
	Warnings   []string // one line each, as the worklog says them
}

// Refresh reconciles the records with GitHub, Linear and rex (`refresh`, ADR 0011): merged work
// moves to DONE, a finished `fresh` dispatch's tab closes and its checkout goes. What the
// worklog's guards leave for later (a tab whose agent still works) is skipped, not an error. It
// needs no journal. The records of the projects of the GitHub
// identities skip, by name, "" being the default one, are left as they are.
func (c *Client) Refresh(ctx context.Context, skip []string) (Refreshed, error) {
	in := map[string]any{}
	if len(skip) > 0 {
		in["skip_identities"] = skip
	}
	out, err := c.call(ctx, "refresh", in)
	if err != nil {
		return Refreshed{}, err
	}
	var v struct {
		Applied    []json.RawMessage `json:"applied"`
		Held       []Held            `json:"held"`
		Waits      []Wait            `json:"waits"`
		Started    []Started         `json:"started"`
		KeptTabs   []KeptTab         `json:"kept_tabs"`
		Unanswered []Unanswered      `json:"unanswered"`
		Warnings   []string          `json:"warnings"`
	}
	if err := json.Unmarshal(out, &v); err != nil {
		return Refreshed{}, fmt.Errorf("worklog note refresh: %w", err)
	}
	return Refreshed{Applied: len(v.Applied), Held: v.Held, Waits: v.Waits, Started: v.Started, KeptTabs: v.KeptTabs, Unanswered: v.Unanswered, Warnings: v.Warnings}, nil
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

// Renewal is what [Client.Renew] did of the tokens that live runs on other machines hold.
type Renewal struct {
	Renewed []string    `json:"renewed"` // the records whose run got one, by id
	Failed  []Unrenewed `json:"failed"`
}

// Unrenewed is a run whose tokens are due and could not be renewed: it keeps the ones it has.
type Unrenewed struct {
	Item    string `json:"item"`
	Machine string `json:"machine"`
	Reason  string `json:"reason"`
}

// Renew renews the tokens of the live runs on other machines that are past half their life (`worklog
// renew`). It writes no record.
func (c *Client) Renew(ctx context.Context) (Renewal, error) {
	args := []string{"renew"}
	if c.config != "" {
		args = append(args, "--config", c.config)
	}
	var v Renewal
	out, err := c.run(ctx, args...)
	if err == nil {
		err = json.Unmarshal(out, &v)
	}
	if err != nil {
		return Renewal{}, fmt.Errorf("worklog renew: %w", err)
	}
	return v, nil
}

// Tend has the worklog prepare what the runs start from and remove what none can use (`worklog environment tend`).
// It waits for no preparation.
func (c *Client) Tend(ctx context.Context, in vocab.Tend) (vocab.Tended, error) {
	b, err := json.Marshal(in)
	if err != nil {
		return vocab.Tended{}, err
	}
	args := []string{"environment", "tend"}
	if c.config != "" {
		args = append(args, "--config", c.config)
	}
	var v vocab.Tended
	out, err := c.run(ctx, append(args, string(b))...)
	if err == nil {
		err = json.Unmarshal(out, &v)
	}
	if err != nil {
		return vocab.Tended{}, fmt.Errorf("worklog environment tend: %w", err)
	}
	return v, nil
}

// Preflight is one harness's answer to [Client.Preflight], one line each: what its sandboxed
// launch lacks, and what may get it refused.
type Preflight struct {
	Harness     string   `json:"harness"`
	Environment string   `json:"environment"` // the configured environment the launch is in; "" for the harness's own sandbox key's
	ReviewOnly  bool     `json:"review_only"` // about a reviewer in the default playpen alone: it holds no work
	Failures    []string `json:"failures"`
	Warnings    []string `json:"warnings"`
}

// PreflightKey names harness in the configured environment called environment, as
// `<environment>/<harness>`; the harness alone for "", its own sandbox key's.
func PreflightKey(environment, harness string) string {
	if environment == "" {
		return harness
	}
	return environment + "/" + harness
}

// key is what Client.Preflight answers p by: PreflightKey's, which is what holds work, but for a
// review-only entry one that no environment's name can give, beside the harness's own.
func (p Preflight) key() string {
	if p.ReviewOnly {
		return "+review/" + p.Harness
	}
	return PreflightKey(p.Environment, p.Harness)
}

// MachinePreflight is what one of the worklog's configured machines lacks, one line each.
type MachinePreflight struct {
	Machine    string   `json:"machine"`
	Unanswered bool     `json:"unanswered"` // it does not answer: nothing else is known of it
	Failures   []string `json:"failures"`
}

// Preflight is what each harness's sandboxed launch lacks on the worklog's PATH, which is
// bosun's (`preflight`): every configured harness by PreflightKey, and the review-only entries
// by keys of their own. With it is what each configured machine lacks.
func (c *Client) Preflight(ctx context.Context) (map[string]Preflight, []MachinePreflight, error) {
	out, err := c.call(ctx, "preflight", map[string]any{})
	if err != nil {
		return nil, nil, err
	}
	var v struct {
		Harnesses []Preflight        `json:"harnesses"`
		Machines  []MachinePreflight `json:"machines"`
	}
	if err := json.Unmarshal(out, &v); err != nil {
		return nil, nil, fmt.Errorf("worklog note preflight: %w", err)
	}
	hm := make(map[string]Preflight, len(v.Harnesses))
	for _, h := range v.Harnesses {
		hm[h.key()] = h
	}
	return hm, v.Machines, nil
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

// Jira is the Jira source of a project, as the worklog's config declares it (`projects."o/r".jira`).
type Jira struct {
	Project        string   `json:"project"`         // <site>/<KEY>, such as acme/ENG
	TrustedAuthors []string `json:"trusted_authors"` // the site's, each jira:<accountId>
}

// ProjectInfo is one configured project's (or `<owner>/*` owner table's) Linear or Jira source and
// effective allowed accounts, as `worklog note projects` returns them.
type ProjectInfo struct {
	Linear   *Linear
	Jira     *Jira
	Accounts []string // effective perimeter; nil when omitted (older worklog)
	// Environment is the environment its runs work in (ADR 0032), named or by default; "" for none.
	Environment string
	// EnvironmentPerRun is whether each run gets one of several environments, which Environment then does not say.
	EnvironmentPerRun bool
	// Elsewhere is whether its runs may go to another machine than the worklog's (ADR 0033).
	Elsewhere bool
	// Identity is the GitHub identity its work is done under, its name and gh_config_dir alone; the zero
	// one is the default.
	Identity identity.Identity
}

// ProjectConfigs is what `worklog note projects` returns: each declared project and `<owner>/*`
// owner table, plus the default accounts and environment for any project not listed and each
// configured account's harness kind.
type ProjectConfigs struct {
	DefaultAccounts []string // those of any project not listed; nil when omitted (older worklog)
	// DefaultEnvironment is the environment the runs of any project not listed work in; "" for none.
	DefaultEnvironment string
	// DefaultEnvironmentPerRun is ProjectInfo.EnvironmentPerRun of any project not listed.
	DefaultEnvironmentPerRun bool
	AccountKinds             map[string]string      // account name to harness kind; nil when omitted (older worklog)
	Repos                    map[string]ProjectInfo // by owner/repo
	Wildcards                map[string]ProjectInfo // by owner, from `<owner>/*`
	FollowupLabel            string                 // the label of filed follow-ups; "" from an older worklog
	// NeedsLabelPrefix starts an issue's label that adds a need (vocab.Needs); "" for none.
	NeedsLabelPrefix string
}

// LinearFor returns the effective Linear mapping of repo: its explicit entry, else its owner's
// `<owner>/*` entry.
func (p ProjectConfigs) LinearFor(repo string) (Linear, bool) {
	if r, ok := lookupFold(p.Repos, repo); ok && r.Linear != nil {
		return *r.Linear, true
	}
	if owner, _, ok := strings.Cut(repo, "/"); ok && p.infoFor(repo).Jira == nil {
		if w, ok := lookupFold(p.Wildcards, owner); ok && w.Linear != nil {
			return *w.Linear, true
		}
	}
	return Linear{}, false
}

// JiraFor returns the Jira mapping of repo, which only its explicit entry has: a Jira project is one
// repository's (ADR 0034).
func (p ProjectConfigs) JiraFor(repo string) (Jira, bool) {
	if r, ok := lookupFold(p.Repos, repo); ok && r.Jira != nil {
		return *r.Jira, true
	}
	return Jira{}, false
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

// EnvironmentFor returns the environment repo's runs work in: its explicit entry's, which the
// worklog has merged with its owner's, else its owner's `<owner>/*` one, else the default; "" for none.
func (p ProjectConfigs) EnvironmentFor(repo string) string { return p.infoFor(repo).Environment }

// EnvironmentPerRunFor returns whether each of repo's runs gets one of several environments, from the entry
// EnvironmentFor reads.
func (p ProjectConfigs) EnvironmentPerRunFor(repo string) bool {
	return p.infoFor(repo).EnvironmentPerRun
}

// ElsewhereFor returns whether repo's runs may go to another machine, from the entry EnvironmentFor reads.
func (p ProjectConfigs) ElsewhereFor(repo string) bool { return p.infoFor(repo).Elsewhere }

// IdentityFor returns the identity repo's work is done under, from the entry EnvironmentFor reads. For
// `<owner>/*` it is that of the owner's table.
func (p ProjectConfigs) IdentityFor(repo string) identity.Identity { return p.infoFor(repo).Identity }

// Declared is every project the config has, sorted, an owner's table as `<owner>/*`.
func (p ProjectConfigs) Declared() []string {
	repos := slices.Collect(maps.Keys(p.Repos))
	for owner := range p.Wildcards {
		repos = append(repos, owner+"/*")
	}
	slices.Sort(repos)
	return repos
}

func (p ProjectConfigs) infoFor(repo string) ProjectInfo {
	if r, ok := lookupFold(p.Repos, repo); ok {
		return r
	}
	owner, _, _ := strings.Cut(repo, "/")
	if w, ok := lookupFold(p.Wildcards, owner); ok {
		return w
	}
	return ProjectInfo{Environment: p.DefaultEnvironment, EnvironmentPerRun: p.DefaultEnvironmentPerRun}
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

// Projects reads each declared project's (and `<owner>/*` table's) Linear or Jira source and effective
// perimeter, and the default accounts and environment (`projects`).
func (c *Client) Projects(ctx context.Context) (ProjectConfigs, error) {
	out, err := c.call(ctx, "projects", map[string]any{})
	if err != nil {
		return ProjectConfigs{}, err
	}
	var v struct {
		DefaultAccounts    []string          `json:"default_accounts"`
		DefaultEnvironment string            `json:"default_environment"`
		DefaultPerRun      bool              `json:"default_environment_per_run"`
		AccountKinds       map[string]string `json:"account_kinds"`
		Projects           []struct {
			Repo        string   `json:"repo"`
			Linear      *Linear  `json:"linear"`
			Jira        *Jira    `json:"jira"`
			Accounts    []string `json:"accounts"`
			Environment string   `json:"environment"`
			PerRun      bool     `json:"environment_per_run"`
			Elsewhere   bool     `json:"elsewhere"`
			Identity    *struct {
				Name        string `json:"name"`
				GHConfigDir string `json:"gh_config_dir"`
			} `json:"identity"`
		} `json:"projects"`
		FollowupLabel    string `json:"followup_label"`
		NeedsLabelPrefix string `json:"needs_label_prefix"`
	}
	if err := json.Unmarshal(out, &v); err != nil {
		return ProjectConfigs{}, fmt.Errorf("worklog note projects: %w", err)
	}
	pcs := ProjectConfigs{
		DefaultAccounts:          v.DefaultAccounts,
		DefaultEnvironment:       v.DefaultEnvironment,
		DefaultEnvironmentPerRun: v.DefaultPerRun,
		AccountKinds:             v.AccountKinds,
		Repos:                    map[string]ProjectInfo{},
		Wildcards:                map[string]ProjectInfo{},
		FollowupLabel:            v.FollowupLabel,
		NeedsLabelPrefix:         v.NeedsLabelPrefix,
	}
	for _, p := range v.Projects {
		info := ProjectInfo{Linear: p.Linear, Jira: p.Jira, Accounts: p.Accounts, Environment: p.Environment, EnvironmentPerRun: p.PerRun, Elsewhere: p.Elsewhere}
		if i := p.Identity; i != nil {
			info.Identity = identity.Identity{Name: i.Name, GHConfigDir: i.GHConfigDir}
		}
		if owner, star, ok := strings.Cut(p.Repo, "/"); ok && star == "*" {
			pcs.Wildcards[owner] = info
		} else {
			pcs.Repos[p.Repo] = info
		}
	}
	return pcs, nil
}
