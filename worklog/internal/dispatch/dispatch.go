// Package dispatch starts work on a ref or a work item (spec §9.2): task_dispatch's logic. A
// work item is a record (ADR 0021): the dispatch reads its prompt and writes its marker and its
// claim there.
//
// Mode session prompts the project's session through package send, the path of
// `worklog send`, which records the prompted pane on the record. Mode fresh gives the ref,
// or a batch, a workspace of its own (ADR 0004), starts an agent there under rex, then
// records the agent's pane and workspace on the record, through the engine. Dispatched fresh
// again, as after an escalation, it reuses the workspace, and first closes its previous agent's
// tab under the guards refresh closes a finished one's with (CloseTab), or refuses while that
// agent runs. It finds it by the record's marker and, for a record with none, by the name it is
// about to give the new agent.
//
// A dispatch claims its record: it moves it to IN_PROGRESS in the same mutation that records
// the marker, before the prompt is typed into the agent, so the claim is on disk before any
// work can start. A record that is claimed already is refused, naming its state. Two states are
// dispatched again on purpose, the ones a stopped worker leaves a record in: WAITING, as after
// an escalation (spec §9.2 step 9), and IN_REVIEW, as bosun's unblock pass does; the state is how
// they are told apart from a claim, since a worker that is running leaves its record
// IN_PROGRESS (record.Record.CheckClaim). A batch is claimed with its members, the records whose
// `batch` names it: one that someone else has refuses the whole dispatch (record.Tx.Claim).
//
// A fresh dispatch on a harness of kind claude names its agent's session, and a later one of the
// same record resumes it (session.go).
//
// The order is the failure contract: workspace, then agent, then claim, then prompt. A
// workspace that fails partway is removed, never one that was there before. A rex failure
// leaves the workspace in place and the record as it was; a claim that cannot be written after
// the agent started reports the pane, so the user can record it by hand, and a prompt that is
// not taken puts the record back.
//
// Like every package but main, this one reads neither the environment nor the cwd: the
// Dispatcher carries the configuration, the executables' paths and their environment.
package dispatch

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/firefly-engineering/quartermaster/internal/quota"
	"github.com/firefly-engineering/quartermaster/internal/tracker"
	"github.com/firefly-engineering/quartermaster/internal/vocab"
	"github.com/firefly-engineering/quartermaster/worklog/internal/channel"
	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/engine"
	"github.com/firefly-engineering/quartermaster/worklog/internal/hosttools"
	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
	"github.com/firefly-engineering/quartermaster/worklog/internal/publish"
	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
	"github.com/firefly-engineering/quartermaster/worklog/internal/sandbox"
	"github.com/firefly-engineering/quartermaster/worklog/internal/send"
	"github.com/firefly-engineering/quartermaster/worklog/internal/trust"
)

// The modes.
const (
	Session = "session" // prompt the project's session; the default
	Fresh   = "fresh"   // a new workspace and a new agent
)

// tool names the mutation in the commit message.
const tool = "task_dispatch"

// The summaries a dispatch writes on the record it moves to IN_PROGRESS.
const (
	freshSummary   = "dispatched to a fresh agent"
	sessionSummary = "dispatched to the project's session"
)

// Dispatcher dispatches refs and work items. The caller resolves every field.
type Dispatcher struct {
	Config config.Config
	Meter  quota.Meter     // reads the quotas a tier's channels draw on (ADR 0024); the zero Meter reads none
	Engine *engine.Engine  // the records' only writer
	Host   hosttools.Tools // rex, jj and git
	// Beadwork reads a private task for a fresh dispatch's prompt (ADR 0017); nil when no project
	// has a private tracker, which a beadwork ref's dispatch reports.
	Beadwork tracker.Tracker
	// Sandbox prepares the fresh dispatch of a harness with sandbox = "playpen" (ADR 0025).
	Sandbox sandbox.Playpen
	// Unattended says nobody chose this dispatch: a session send takes no agent started by hand
	// (send.Sender.Unattended), and any tab a fresh or session dispatch spawns gets
	// Config.Dispatch.UnattendedLabelPrefix before its label.
	Unattended bool
	// patience is how long a fresh dispatch waits for its agent to start; zero is rex's own.
	patience time.Duration
}

// Result is a dispatch's outcome.
type Result struct {
	Ref       string // the ref; "" for a batch
	Mode      string
	Item      string // the record; "" when a ref has none (session only)
	Path      string // the record's file, or the records' directory when there is none
	To        string // the workspace label prompted
	Pane      string // the pane prompted
	Workspace string // fresh: the ref's or the batch's workspace
	Reused    bool   // fresh: the workspace existed already
	Closed    string // fresh: the tab of the record's previous worker, closed first; "" for none
	Model     string // the model of the channel the agent runs on (ADR 0024), by its config name
	Harness   string // the harness of that channel
	// Warnings are one line each: a quota ahead of pace that the dispatch used anyway, as no
	// qualifying channel had headroom, or a session tab rename that failed.
	Warnings []string
	Note     engine.FilesResult
}

// Dispatch starts work on ref, whose record, if any, is found by it, in mode (Session when
// ""). instruction, when not blank, is added to the prompt. date, YYYY-MM-DD, names the commit
// of the mutations and the move's close date; records are not dated.
func (d Dispatcher) Dispatch(ctx context.Context, date string, ref note.Ref, mode, instruction string) (Result, error) {
	return d.dispatch(ctx, date, mode, instruction, func(s *record.Store) (job, error) {
		rec, err := s.ByRef(ref)
		if errors.Is(err, record.ErrNotFound) {
			rec, err = nil, nil
		}
		if err != nil {
			return job{}, err
		}
		repo, err := projectOf(ref, rec)
		return job{ref: &ref, repo: repo, rec: rec}, err
	})
}

// DispatchItem starts work on record id, as Dispatch does. A record with a ref is dispatched as
// its ref. A batch, a record with none, is dispatched in its project (`repo`), with its prompt;
// its fresh workspace, jj workspace, git branch and agent are named after id.
func (d Dispatcher) DispatchItem(ctx context.Context, date, id, mode, instruction string) (Result, error) {
	return d.dispatch(ctx, date, mode, instruction, func(s *record.Store) (job, error) {
		rec, err := s.Get(id)
		if errors.Is(err, record.ErrNotFound) {
			return job{}, fmt.Errorf("no record %s", id)
		}
		if err != nil {
			return job{}, err
		}
		switch rec.Kind {
		case record.KindDecision, record.KindAction, record.KindRitual, record.KindEvent:
			return job{}, fmt.Errorf("%s is a %s, not work to start", id, rec.Kind)
		case record.KindTriage:
			// A triage is settled in the project's session, where its agent labels and comments
			// (bosun's triage pass); it has no code of its own to check out.
			if mode == Fresh {
				return job{}, fmt.Errorf("%s is a %s, which is dispatched in %s mode only", id, rec.Kind, Session)
			}
		}
		if !rec.Open() {
			return job{}, fmt.Errorf("not dispatched: %s is %s: %w", id, rec.State, record.ErrClaimed)
		}
		if rec.Ref != (note.Ref{}) {
			repo, err := projectOf(rec.Ref, rec)
			return job{ref: &rec.Ref, repo: repo, rec: rec}, err
		}
		p, err := rec.Prompt()
		switch {
		case err != nil:
			return job{}, err
		case p == nil || send.Text(p) == "":
			return job{}, fmt.Errorf("%s has no ref and no prompt to start it with: item_upsert its prompt", id)
		case strings.HasPrefix(id, "-") || strings.HasPrefix(id, wsPrefix):
			return job{}, fmt.Errorf("%s names a batch's workspace and branch, so it cannot start with - or %s", id, wsPrefix)
		case rec.Repo == "":
			return job{}, fmt.Errorf("%s has no repo: item_upsert its project", id)
		}
		return job{repo: rec.Repo, rec: rec}, nil
	})
}

// dispatch starts work on the job find picks from the records. A record that cannot be claimed
// is refused here, before anything else.
func (d Dispatcher) dispatch(ctx context.Context, date, mode, instruction string, find func(*record.Store) (job, error)) (Result, error) {
	if mode == "" {
		mode = Session
	}
	if mode != Session && mode != Fresh {
		return Result{}, fmt.Errorf("mode %q: want %s or %s", mode, Session, Fresh)
	}
	if !note.IsDate(date) {
		return Result{}, fmt.Errorf("not a date: %q, want YYYY-MM-DD", date)
	}
	j, err := find(d.store())
	if err != nil {
		return Result{}, err
	}
	res := Result{Mode: mode, Path: filepath.Join(d.Engine.Repo, d.Engine.Dir, record.Dir)}
	if j.ref != nil {
		res.Ref = j.ref.String()
	}
	if j.rec != nil {
		if err := d.store().CheckClaim(j.rec); err != nil {
			return Result{}, fmt.Errorf("not dispatched: %w", err)
		}
		res.Item, res.Path = j.rec.ID, d.store().Path(j.rec.ID)
	}
	if mode == Session {
		return d.session(ctx, date, j, instruction, res)
	}
	return d.fresh(ctx, date, j, instruction, res)
}

func (d Dispatcher) store() *record.Store { return &record.Store{Engine: d.Engine} }

// job is what a dispatch starts work on: a ref and its record, if any, or a batch, a record
// with no ref.
type job struct {
	ref  *note.Ref      // nil for a batch
	repo string         // the project, owner/repo
	rec  *record.Record // nil for a ref with none
}

// name names a fresh dispatch's workspace directory, jj workspace and git branch: its ref's
// (vocab.Branch), or a batch's item id.
func (j job) name() string {
	if j.ref == nil {
		return j.rec.ID
	}
	return vocab.Branch(*j.ref)
}

// suffix ends the name of a fresh dispatch's agent, `<repo>-<suffix>`: a GitHub issue's number,
// else its name.
func (j job) suffix() string {
	if j.ref != nil && !j.ref.Linear() && !j.ref.Beadwork() {
		return strconv.Itoa(j.ref.N)
	}
	return j.name()
}

// projectOf is the project ref's work is done in: a GitHub ref's repo, a Linear ref's the repo
// of its record, which a Linear ref must have (ADR 0013). A beadwork ref names its repo, and its
// record, if it has one, must name that project: a private task is dispatched where it lives
// (ADR 0017).
func projectOf(ref note.Ref, rec *record.Record) (string, error) {
	if ref.Beadwork() {
		if rec != nil && rec.Repo != ref.Repo {
			return "", fmt.Errorf("%s, the record of %s, is in the project %q: set its repo to %s", rec.ID, ref, rec.Repo, ref.Repo)
		}
		return ref.Repo, nil
	}
	if !ref.Linear() {
		return ref.Repo, nil
	}
	if rec == nil {
		return "", fmt.Errorf("no record for %s: a Linear ref belongs to the project its record names, so item_upsert it with a repo first", ref)
	}
	if rec.Repo == "" {
		return "", fmt.Errorf("%s, the record of %s, has no repo: item_upsert its project", rec.ID, ref)
	}
	return rec.Repo, nil
}

// prompt starts a fresh dispatch's work: `/implement <url>`, a private task's text (see
// privatePrompt), or a batch's own prompt, with instruction after it. A sandboxed worker is told
// to publish nothing (send.ClosingSandboxed ends its prompt), only which bookmark to make.
func (d Dispatcher) prompt(ctx context.Context, j job, instruction string, sandboxed bool) (string, error) {
	if j.ref != nil && j.ref.Beadwork() {
		return d.privatePrompt(ctx, *j.ref, instruction, sandboxed)
	}
	if j.ref != nil {
		publish := j.publish(*j.ref)
		if sandboxed {
			publish = bookmark(j.name())
		}
		return implement(*j.ref, publish+instructionTail(instruction)), nil
	}
	p, err := j.rec.Prompt()
	if err != nil {
		return "", err
	}
	text := send.Text(p)
	if instruction = strings.TrimSpace(instruction); instruction != "" {
		text += "\n\n" + instruction
	}
	return text, nil
}

// session sends the record's prompt to its workspace, or `/implement <url>` to the project's, as
// `worklog send` does: to an available agent of the record's harness, whose pane the record
// records, in the mutation that claims it. A batch always has a prompt, so only a ref reaches
// the second.
func (d Dispatcher) session(ctx context.Context, date string, j job, instruction string, res Result) (Result, error) {
	ref, rec := j.ref, j.rec
	s := send.Sender{Config: d.Config, Meter: d.Meter, Engine: d.Engine, Host: d.Host, Unattended: d.Unattended}
	var sent send.Sent
	var err error
	p := (*note.Prompt)(nil)
	if rec != nil {
		if p, err = rec.Prompt(); err != nil {
			return Result{}, err
		}
	}
	if p != nil {
		sent, err = s.Claim(ctx, filepath.Join(d.Engine.Repo, d.Engine.Dir), date, rec.ID, instruction, sessionSummary)
	} else {
		pr := send.Prompt{
			Repo: j.repo, Checkout: d.Config.Projects.Project(j.repo).Path,
			Text: implement(*ref, instruction), Date: date, Ref: ref.String(),
		}
		if rec != nil {
			pr.Tier, pr.Item, pr.Claim = rec.Tier, rec.ID, sessionSummary
		}
		sent, err = s.Deliver(ctx, pr)
	}
	if err != nil {
		return Result{}, err
	}
	res.To, res.Pane, res.Note = sent.To, sent.Pane, sent.Note
	res.Model, res.Harness, res.Warnings = sent.Model, sent.Harness, sent.Warnings
	return res, nil
}

// fresh creates or reuses the job's workspace, starts an agent on the channel the record's tier
// resolves to in it, claims the record with the agent's pane and workspace, then prompts the agent.
func (d Dispatcher) fresh(ctx context.Context, date string, j job, instruction string, res Result) (Result, error) {
	rec := j.rec
	if rec == nil {
		return Result{}, fmt.Errorf("no record for %s: a fresh dispatch records its agent on one, so item_upsert it first", j.ref)
	}
	checkout := d.Config.Projects.Project(j.repo).Path
	switch {
	case checkout == "":
		return Result{}, fmt.Errorf("neither projects.root nor projects.%q.path is set: a fresh dispatch needs the checkout", j.repo)
	case d.Config.Dispatch.WorkspaceRoot == "":
		return Result{}, errors.New("dispatch.workspace_root is not set")
	case d.Host.Rex.Run == nil:
		return Result{}, errors.New("rex not found on PATH")
	}
	// A record that ran before keeps its channel while it has headroom: an unblock goes back to
	// the model that began the work.
	on, err := channel.Resolver{Config: d.Config, Meter: d.Meter}.Tier(ctx, j.repo, rec.Tier, channel.Previous{Model: rec.Model, Harness: rec.Harness})
	if err != nil {
		return Result{}, fmt.Errorf("%s: a fresh dispatch needs the program to start: %w", rec.ID, err)
	}
	harness := on.Harness
	res.Model, res.Harness = on.Model, on.HarnessName
	if w := on.Warning(); w != "" {
		res.Warnings = []string{w}
	}
	// What the launch lacks is said before anything is closed or made.
	if lacks, _ := sandbox.Preflight(d.Config, d.Sandbox.Host.Env, on.HarnessName); len(lacks) > 0 {
		return Result{}, fmt.Errorf("%s: not dispatched, the sandbox preflight fails:\n%s", rec.ID, strings.Join(lacks, "\n"))
	}
	sandboxCheckout := ""
	if harness.Sandbox != "" {
		sandboxCheckout = d.Config.Projects.Project(j.repo).Checkout()
	}
	// Refused here, before anything is closed or made.
	if sandboxCheckout == config.CheckoutWorkspace {
		if err := d.Sandbox.CheckShared(); err != nil {
			return Result{}, fmt.Errorf("%s: not dispatched: %w", rec.ID, err)
		}
	}
	wsName := j.name()
	ws := checkoutPath(d.Config.Dispatch.WorkspaceRoot, j.repo, wsName)
	// A record whose run was reworked works in the rework's checkout: a dispatch again goes on
	// there.
	suffix := j.suffix()
	if at := checkoutPath(d.Config.Dispatch.WorkspaceRoot, j.repo, wsName+reworkSuffix); rec.WS == at {
		wsName, ws = wsName+reworkSuffix, at
	}
	// The marker must be writable before anything is made that it would record.
	if err := (note.Dispatch{Pane: "-", Workspace: ws}).Check(); err != nil {
		return Result{}, fmt.Errorf("dispatch.workspace_root: %w", err)
	}
	if fi, err := os.Stat(checkout); err != nil || !fi.IsDir() {
		return Result{}, fmt.Errorf("no checkout of %s at %s: clone it there, or set projects.%q.path", j.repo, checkout, j.repo)
	}
	// The prompt is read first: a private task that cannot be read leaves nothing behind.
	text, err := d.prompt(ctx, j, instruction, harness.Sandbox != "")
	if err != nil {
		return Result{}, err
	}
	// A dispatch again starts its worker where the last one stopped: that one's tab goes before
	// anything is created, so two agents never write in one checkout, a refusal leaves nothing
	// behind, and its name is free again.
	if res.Closed, err = d.closePrevious(ctx, rec); err != nil {
		return Result{}, err
	}
	// The marker is only one way to find that worker: a record whose marker was lost has none.
	// Rex knows the agent by the name this dispatch is about to give.
	_, repo, _ := strings.Cut(j.repo, "/")
	named, err := d.closeNamed(ctx, rec, repo, suffix, ws)
	if err != nil {
		return Result{}, err
	}
	if named != "" {
		if res.Closed != "" {
			res.Closed += ", "
		}
		res.Closed += named
	}
	// The project's workspace, created when it has none, goes before the checkout is made.
	project, _, err := send.ProjectWorkspace(ctx, d.client(), d.Config.Projects, j.repo)
	if err != nil {
		return Result{}, err
	}
	// Naming the agent only reads, after the close that frees the name. Another agent may take
	// the name before this one starts: nothing here guards that race.
	taken, err := d.agentNames(ctx)
	if err != nil {
		return Result{}, err
	}
	agentName := send.AgentName(repo, suffix, taken)
	if res.Reused, err = d.workspace(ctx, j.repo, checkout, ws, wsName, sandboxCheckout); err != nil {
		return Result{}, err
	}
	res.Workspace = ws
	// A sandboxed run starts with no report from the run before, so refresh never confuses an
	// earlier report with this run's.
	if res.Reused && harness.Sandbox != "" {
		if err := removeReport(ws); err != nil {
			return Result{}, fmt.Errorf("removing the previous run's report: %w; workspace %s is left in place, and %s is not moved", err, ws, rec.ID)
		}
	}
	// A clone reused for a sandboxed run cannot fetch: origin's branches go in as a file.
	bundled := res.Reused && harness.Sandbox != "" && IsClone(ws)
	if bundled {
		if err := d.originBundle(ctx, checkout, ws); err != nil {
			return Result{}, fmt.Errorf("bringing origin's branches into the clone: %w; workspace %s is left in place, and %s is not moved", err, ws, rec.ID)
		}
	}

	// agy asks about a folder it does not know, and the agent would wait on the answer. A
	// sandboxed agy trusts it in its profile's own file (sandbox.Prepare), never the host's.
	if harness.TrustFile != "" && harness.Sandbox == "" {
		if err := trust.Add(harness.TrustFile, ws); err != nil {
			return Result{}, fmt.Errorf("trusting the checkout in trust_file: %w; workspace %s is left in place, and %s is not moved", err, ws, rec.ID)
		}
	}

	// A claude or antigravity worker's session is resumed, or a new one started to resume later.
	s := newSession(rec, on, ws, res.Reused)

	// A sandboxed harness starts through playpen, its program and arguments after playpen's. Its
	// profile's launch lock is held until the agent has reported its first status.
	args := on.Argv()
	release := func() {}
	defer func() { release() }()
	if harness.Sandbox != "" {
		run := sandbox.Run{
			Repo: j.repo, Project: checkout, Checkout: ws, Name: wsName,
			// A clone kept from before the project's mode changed shares nothing.
			Shared:  sandboxCheckout == config.CheckoutWorkspace && !IsClone(ws),
			Program: harness.SandboxProgram(), Args: on.SandboxArgv(), Account: d.Config.Account[harness.AccountName()],
			Kind: harness.Kind, Harness: on.HarnessName, AccountName: harness.AccountName(), Toolchain: harness.SandboxToolchain,
			Devshells: d.Config.DevshellRefs(j.repo), Library: d.Config.SandboxDevshell,
		}
		unlock, err := d.Sandbox.Lock(ctx, run)
		if err != nil {
			return Result{}, fmt.Errorf("sandboxing the run: %w; workspace %s is left in place, and %s is not moved", err, ws, rec.ID)
		}
		release = sync.OnceFunc(unlock)
		argv, err := d.Sandbox.Prepare(ctx, run)
		if err != nil {
			return Result{}, fmt.Errorf("sandboxing the run: %w; workspace %s is left in place, and %s is not moved", err, ws, rec.ID)
		}
		harness.Command, args = argv[0], argv[1:]
	}

	// The agent starts idle, with nothing to work on: the claim goes to disk before it is told.
	c := d.client()
	// playpen refuses with one line and exits, which rex sees as an agent not started yet: its
	// line on the screen ends the wait.
	var over []func([]byte) error
	if harness.Sandbox != "" {
		over = append(over, refused)
	}
	tabLabel := agentName
	if d.Unattended {
		tabLabel = send.PrefixTabLabel(d.Config.Dispatch.UnattendedLabelPrefix, tabLabel)
	}
	start := func() (string, error) {
		return send.Start(ctx, c, harness, s.argv(args), project.ID, ws, agentName, tabLabel, over...)
	}
	pane, err := start()
	// A session that cannot be resumed gets a new agent, once, in its place; a refused launch
	// would be refused again. Its tab is closed first, so two agents never write in one checkout.
	var gave *send.GivenUp
	if s.resume && errors.As(err, &gave) && gave.Left == nil && !errors.Is(err, errRefused) && ctx.Err() == nil {
		s = s.lost()
		pane, err = start()
	}
	release()
	if err != nil {
		return Result{}, fmt.Errorf("%w; workspace %s is left in place, and %s is not moved", err, ws, rec.ID)
	}
	res.To, res.Pane = project.Label, pane

	var prev []*record.Record
	res.Note, err = d.store().Mutate(ctx, date, tool, func(tx *record.Tx) (_ string, err error) {
		prev, err = tx.Claim(rec.ID, s.summary(), date, func(r *record.Record) {
			r.StartRun()
			r.SetPane(pane) // before ws is set
			r.WS, r.Model, r.Harness = ws, on.Model, on.HarnessName
			r.Session, r.Account = s.id, s.account
			// A spare checkout the run now works in is one no longer.
			if r.SpareWS == ws {
				r.SpareWS = ""
			}
		})
		return "claim " + rec.ID + " for pane " + pane, err
	})
	if err != nil {
		return Result{}, fmt.Errorf("the agent started in pane %s, workspace %s, but %s is not claimed: %w; it was not prompted",
			pane, ws, rec.ID, err)
	}

	closing := send.Closing(send.Item(rec.ID), res.Path)
	if harness.Sandbox != "" {
		closing = send.ClosingSandboxed() // no worklog tool inside the boundary
		if d.asksLessons(j) {
			closing += " " + publish.LessonsFormat()
		}
	}
	// A resumed session has the work already.
	if s.resume {
		if text, err = d.followUp(j, instruction); err != nil {
			return Result{}, err
		}
	}
	// Every fresh dispatch pastes into a new agent nobody types into.
	prompt := harness.UnattendedPrompt(text)
	if bundled {
		prompt += "\n\n" + BundleNote
	}
	prompt += "\n\n" + closing
	if err := c.AgentPrompt(ctx, pane, prompt); err != nil {
		left := "workspace " + ws + " is left in place, with its tab, pane " + pane
		if uerr := d.store().Unclaim(ctx, date, tool, prev); uerr != nil {
			return Result{}, fmt.Errorf("%w; %s, and %s is still claimed: %v", err, left, rec.ID, uerr)
		}
		return Result{}, fmt.Errorf("%w; %s, and %s is not moved", err, left, rec.ID)
	}
	return res, nil
}

// asksLessons reports whether the run of j's record will be reworked (spec §9.2), so its
// worker is asked for lessons: the project has the rework stage, the record is no batch and no
// run of it was published or reworked (a rework the claim keeps included), and it carries no opt-out label.
func (d Dispatcher) asksLessons(j job) bool {
	rec := j.rec
	opt := d.Config.Stages.OptOutLabel
	return d.Config.StagesFor(j.repo).Rework != nil && rec.Kind != record.KindBatch && len(rec.Branches) == 0 && rec.SpareWS == "" && !rec.KeepsRework() &&
		(opt == "" || !slices.ContainsFunc(rec.Labels, func(l string) bool { return strings.EqualFold(l, opt) }))
}

// errRefused is a launch playpen refused.
var errRefused = errors.New("playpen refused the run")

// refused is playpen's refusal on screen as an error, nil when it shows none. The command line
// typed into the pane is never one: a refusal's line starts `playpen: refusal.`.
func refused(screen []byte) error {
	if line := sandbox.Refusal(screen); line != "" {
		return fmt.Errorf("%w: %s", errRefused, line)
	}
	return nil
}

// closePrevious closes the tab of the worker a fresh dispatch of it started before, under
// CloseTab's guards, and returns the tab it closed. A marker with no ws= records a session
// send's pane, never closed. It refuses while that worker is working or blocked, and while its
// tab stays for any other reason.
func (d Dispatcher) closePrevious(ctx context.Context, rec *record.Record) (string, error) {
	if rec.Pane == "" || rec.WS == "" {
		return "", nil
	}
	c := d.client()
	tab, err := CloseTab(ctx, c, c.AgentList, rec.Pane, rec.WS)
	var kept *Kept
	switch {
	case errors.As(err, &kept) && kept.Running():
		return "", fmt.Errorf("%s: its worker is still running: %s in pane %s is %s; dispatch it again once it is idle or done",
			rec.ID, kept.Name, kept.Pane, kept.Status)
	case err != nil:
		return "", fmt.Errorf("%s: not dispatched again: %w", rec.ID, err)
	}
	return tab, nil
}

// closeNamed closes the tabs of the agents rex lists under a name a fresh dispatch of repo and
// suffix gives (send.IsAgentName), whatever their counter and whatever the item records, under
// CloseTab's guards in ws. It returns the tabs it closed, joined by ", ". It refuses while one
// is working or blocked, naming its pane, and while a tab stays for any other reason.
func (d Dispatcher) closeNamed(ctx context.Context, rec *record.Record, repo, suffix, ws string) (string, error) {
	c := d.client()
	all, err := c.AgentList(ctx)
	if err != nil {
		return "", err
	}
	var closed []string
	for _, a := range all {
		// The name alone is not enough: another owner's repo of the same name has agents named
		// alike. The agent must also sit in ws or under it. One reporting no cwd cannot be placed,
		// so it does not match; the counter keeps its name apart.
		if a.Name == "" || a.Cwd == "" || !send.IsAgentName(a.Name, repo, suffix) ||
			!send.Within(resolvePath(ws), resolvePath(a.Cwd)) {
			continue
		}
		tab, err := CloseTab(ctx, c, c.AgentList, a.Pane, ws)
		var kept *Kept
		switch {
		case errors.As(err, &kept) && kept.Running():
			return "", fmt.Errorf("%s: an agent of the name this dispatch uses is still running: %s in pane %s is %s; dispatch it again once it is idle or done",
				rec.ID, kept.Name, kept.Pane, kept.Status)
		case err != nil:
			return "", fmt.Errorf("%s: not dispatched again: %w", rec.ID, err)
		case tab != "":
			closed = append(closed, tab)
		}
	}
	return strings.Join(closed, ", "), nil
}

// implement is the prompt that starts work on ref, with instruction after it.
func implement(ref note.Ref, instruction string) string {
	text := "/implement " + ref.URL()
	if instruction = strings.TrimSpace(instruction); instruction != "" {
		text += "\n\n" + instruction
	}
	return text
}

// instructionTail is instruction as a paragraph to append, or nothing when it is blank.
func instructionTail(instruction string) string {
	if instruction = strings.TrimSpace(instruction); instruction == "" {
		return ""
	}
	return "\n\n" + instruction
}

// publish is the paragraph that tells a fresh dispatch's worker to publish its work: push the
// bookmark named like the checkout (the head branch bosun's unblock and merge passes look a
// dispatch's PR up by), open the PR, and move the item to IN_REVIEW. The branch is j.name(),
// the same value that names the checkout. A Linear ref's PR body names the Linear issue, since
// `Fixes #N` would link nothing.
func (j job) publish(ref note.Ref) string {
	branch := j.name()
	closes := fmt.Sprintf("a line `Fixes #%d`", ref.N)
	if ref.Linear() {
		closes = "the Linear issue " + vocab.Branch(ref) + " (" + ref.URL() + ")"
	}
	return fmt.Sprintf("\n\nWhen the work is committed, publish it: create the bookmark `%[1]s` on its commit, push it with `jj git push -b %[1]s`, "+
		"open a pull request from `%[1]s` on the default branch whose body carries %[2]s, "+
		"then move the work item to IN_REVIEW with the pull request's link as its summary.", branch, closes)
}

// publishPrivate is publish for a private task (ADR 0017): the same steps, with no task text in
// the pull request.
func publishPrivate(branch string) string {
	return fmt.Sprintf("\n\nWhen the work is committed, publish it: create the bookmark `%[1]s` on its commit, push it with `jj git push -b %[1]s`, "+
		"open a pull request from `%[1]s` on the default branch, with none of the task in it, "+
		"then move the work item to IN_REVIEW with the pull request's link as its summary.", branch)
}

// bookmark is what a sandboxed worker is told in publish's place (ADR 0025): the publisher
// pushes and opens the pull request from the bookmarks the report names.
func bookmark(branch string) string {
	return fmt.Sprintf("\n\nWhen the work is committed, create the bookmark `%s` on its commit: your report's change names it.", branch)
}

// privatePrompt is the prompt of a private task (ADR 0017): its title, description and
// comments, read through the beadwork tracker, and what the agent must keep out of the pull
// request, whose text others read while the task stays private.
func (d Dispatcher) privatePrompt(ctx context.Context, ref note.Ref, instruction string, sandboxed bool) (string, error) {
	if d.Beadwork == nil {
		return "", fmt.Errorf("%s: no private tracker is available: set projects.%q.private", ref, ref.Repo)
	}
	is, err := d.Beadwork.Issue(ctx, ref)
	if err != nil {
		return "", fmt.Errorf("%s: reading the task: %w", ref, err)
	}
	if is.State != tracker.Open {
		return "", fmt.Errorf("%s is closed: reopen it to dispatch it", ref)
	}
	name := vocab.Branch(ref)
	var b strings.Builder
	fmt.Fprintf(&b, "Implement the private task %s of %s, in this checkout, on its branch `%s`, which is named for you: do not rename it.\n\n", ref.Task, ref.Repo, name)
	fmt.Fprintf(&b, "Title: %s\n", is.Title)
	if desc := strings.TrimSpace(is.Body); desc != "" {
		fmt.Fprintf(&b, "\nDescription:\n%s\n", desc)
	}
	if len(is.Comments) > 0 {
		b.WriteString("\nComments, oldest first:\n")
		for _, c := range is.Comments {
			author := c.Author
			if author == "" {
				author = "(unknown)"
			}
			fmt.Fprintf(&b, "\n%s:\n%s\n", author, strings.TrimSpace(c.Text))
		}
	}
	b.WriteString("\nThe task is private, and the pull request is not. Write the pull request's title and body and every commit message from the diff, " +
		"as a reader who has never seen the task would need them. Never quote the task: not its title, its description, its comments, nor its id.")
	if sandboxed {
		b.WriteString(bookmark(name))
	} else {
		b.WriteString(publishPrivate(name))
	}
	if instruction = strings.TrimSpace(instruction); instruction != "" {
		b.WriteString("\n\n" + instruction)
	}
	return b.String(), nil
}
