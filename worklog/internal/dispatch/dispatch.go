// Package dispatch starts work on a ref or a work item (spec §9.2): task_dispatch's logic. A
// work item is a record (ADR 0021): the dispatch reads its prompt and writes its marker and its
// claim there.
//
// Mode session prompts the project's session through package send, the path of
// `worklog send`, which records the prompted pane on the record. Mode fresh gives the ref,
// or a batch, a jj workspace of its own (ADR 0004), or for a sandboxed harness a local,
// hardlinked clone (clone.go: HTTPSURL, and origin's branches as a bundle file when it is reused;
// ADR 0025), or a jj workspace when the project's `sandbox_checkout` says so, starts an agent
// there under rex, then records the agent's pane, workspace and environment on the record,
// through the engine. A sandboxed harness's host `trust_file` is left alone; a sandboxed agent is
// prepared by the run's environment, told once it has started. Dispatched fresh again, as after an
// escalation, it reuses the workspace, and first closes its previous agent's tab under the guards
// refresh closes a finished one's with (CloseTab), or refuses while that agent runs. It finds it
// by the record's marker and, for a record with none, by the name it is about to give the new
// agent.
//
// A dispatch claims its record: it moves it to IN_PROGRESS in the same mutation that records
// the marker (`pane`, `ws`, `environment`), before the prompt is typed into the agent, so the
// claim is on disk before any work can start. A record that is claimed already is refused, naming
// its state. Two states are dispatched again on purpose, the ones a stopped worker leaves a record
// in: WAITING, as after an escalation (spec §9.2 step 9), and IN_REVIEW, as bosun's unblock pass
// does; the state is how they are told apart from a claim, since a worker that is running leaves
// its record IN_PROGRESS (record.Record.CheckClaim). A batch is claimed with its members, the
// records whose `batch` names it: one that someone else has refuses the whole dispatch
// (record.Tx.Claim).
//
// launch.go starts every new agent, for a fresh dispatch and the three later stages, which each
// prepare only what is theirs: Review, the publisher's sandboxed reviewer (review.go), Stage, a
// later stage's new agent in a run's checkout (stage.go), SendBack, a refused run dispatched again
// with what was refused as files, by the developer or, for a conflict with trunk, by the
// publisher (sendback.go), and Rework, a record's second checkout, always a
// clone, and its agent, which may only read the first (rework.go). offhost.go is what an
// environment that keeps the run's checkout itself, a vm, makes of the one on the host. environment.go decides whether
// a run's agent is in a boundary (Boxed) and its work published from outside (Published), what its environment refuses (Unfit, and
// CheckEnvironments for `config check`), and its cap—a reviewer counted in the environment it
// works in, held under the environment's own lock until the claim (ErrFull). machine.go picks the
// machine and isolation a fresh dispatch goes to, by placement, chosen and held under the machines'
// own locks ([ErrBusy] when none is free, [ErrElsewhere] for a run that would be isolated on another
// machine than this one by what is not built there). away.go is a run there: its machine as a launch reaches it (spot), and its checkout, a
// clone made from a bundle. preflight.go checks a configured machine against what it declares
// (PreflightMachine), which a dispatch does before it chooses one, and servers.go asks each machine's rex
// server, so a pane's id is only ever looked up on its own (Servers). optout.go decides whether a run's issue opts out of the stages (OptedOut), and
// whether its first report may yet be reworked (MayRework).
//
// A fresh dispatch on a harness of kind claude names its agent's session, and a later one of the
// same record resumes it (session.go).
//
// With `[dispatch] fetch_trunk`, a fresh dispatch first brings the main checkout's trunk up to date with
// origin ([FetchTrunk]), before anything reads it, but for a run that is sent back.
//
// The order from there is the failure contract: workspace, then agent, then claim, then prompt. A
// workspace that fails partway is removed, never one that was there before. A rex failure
// leaves the workspace in place and the record as it was; a claim that cannot be written after
// the agent started reports the pane, so the user can record it by hand, and a prompt that is
// not taken puts the record back.
//
// Like every package but main, this one reads neither the environment nor the cwd: the
// Dispatcher carries the configuration, the executables' paths and their environment.
package dispatch

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/firefly-engineering/quartermaster/internal/quota"
	"github.com/firefly-engineering/quartermaster/internal/rex"
	"github.com/firefly-engineering/quartermaster/internal/tracker"
	"github.com/firefly-engineering/quartermaster/internal/vocab"
	"github.com/firefly-engineering/quartermaster/worklog/internal/channel"
	"github.com/firefly-engineering/quartermaster/worklog/internal/checkout"
	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/engine"
	"github.com/firefly-engineering/quartermaster/worklog/internal/environment"
	"github.com/firefly-engineering/quartermaster/worklog/internal/hosttools"
	"github.com/firefly-engineering/quartermaster/worklog/internal/machine"
	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
	"github.com/firefly-engineering/quartermaster/worklog/internal/publish"
	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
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
	Config       config.Config   // the harnesses, models and projects a dispatch routes through
	Meter        quota.Meter     // reads the quotas a tier's channels draw on (ADR 0024); the zero Meter reads none
	Engine       *engine.Engine  // the records' only writer
	Host         hosttools.Tools // rex, jj and git
	Exe          string          // this worklog executable's path, for a closing line's note command; "" falls back to "worklog"
	ClosingFlags config.Flags    // when non-zero, the --config and --vault flags a closing line tells an unsandboxed worker to pass to `worklog note` instead of the MCP tools
	// Machines are the configured machines that are not this one, by name: where a run that goes to one
	// gets its checkout and its tab (away.go).
	Machines map[string]machine.Machine
	// Beadwork reads a private task for a fresh dispatch's prompt (ADR 0017); nil when no project
	// has a private tracker, which a beadwork ref's dispatch reports.
	Beadwork tracker.Tracker
	// Tracker reads the labels of a run's issue, one of which opts it out of the rework (OptedOut).
	Tracker tracker.Tracker
	// Environment is where the agent of a sandboxed run works (ADR 0032), each in the environment
	// it was claimed in, its project's at a new claim; nil refuses its fresh dispatch.
	Environment environment.Environments
	// TempDir is where a throwaway repository for origin's branches is made (originBundle); ""
	// refuses to make one rather than reading TMPDIR.
	TempDir string
	// Unattended says nobody chose this dispatch: a session send takes no agent started by hand
	// (send.Sender.Unattended), and any tab a fresh or session dispatch spawns gets
	// Config.Dispatch's prefix for its role before its label. A later stage (Review, Stage,
	// Rework) is always unattended, whatever this says.
	Unattended bool
	// patience is how long a fresh dispatch waits for its agent to start; zero is rex's own.
	patience time.Duration
	// wait bounds each wait for another machine, and for origin, for a test; zero is each one's own.
	wait time.Duration
}

// Result is a dispatch's outcome.
type Result struct {
	Ref            string // the ref; "" for a batch
	Mode           string
	Item           string // the record; "" when a ref has none (session only)
	Path           string // the record's file, or the records' directory when there is none
	To             string // the workspace label prompted
	Pane           string // the pane prompted
	Workspace      string // fresh: the ref's or the batch's workspace
	Reused         bool   // fresh: the workspace existed already
	Closed         string // fresh: the tab of the record's previous worker, closed first; "" for none
	Model          string // the model of the channel the agent runs on (ADR 0024), by its config name
	Harness        string // the harness of that channel
	HarnessVersion string // the version of Harness the agent started on; "" when unknown
	// Warnings are one line each: a quota ahead of pace that the dispatch used anyway, as no
	// qualifying channel had headroom, a session tab rename that failed, or a trunk that could not be fetched.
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
		repo, err := d.projectOf(ref, rec)
		return job{ref: &ref, repo: repo, rec: rec}, err
	})
}

// DispatchItem starts work on record id, as Dispatch does. A record with a ref is dispatched as
// its ref. A batch, a record with none, is dispatched in its project (`repo`), with its prompt;
// its fresh workspace, jj workspace, git branch and agent are named after id.
func (d Dispatcher) DispatchItem(ctx context.Context, date, id, mode, instruction string) (Result, error) {
	return d.dispatch(ctx, date, mode, instruction, func(s *record.Store) (job, error) { return d.itemJob(s, id, mode) })
}

// DispatchTold is a fresh DispatchItem whose instruction depends on whether the agent is sandboxed,
// which is known only once the dispatch has chosen where it works.
func (d Dispatcher) DispatchTold(ctx context.Context, date, id string, instruction func(sandboxed bool) string) (Result, error) {
	return d.dispatch(ctx, date, Fresh, "", func(s *record.Store) (job, error) {
		j, err := d.itemJob(s, id, Fresh)
		j.told = instruction
		return j, err
	})
}

// itemJob is the job of record id, for a dispatch in mode.
func (d Dispatcher) itemJob(s *record.Store, id, mode string) (job, error) {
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
		repo, err := d.projectOf(rec.Ref, rec)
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
	if j.back != nil {
		instruction = j.back.instruction
	}
	if mode == Session {
		return d.session(ctx, date, j, instruction, res)
	}
	if d, err = d.as(ctx, j.repo); err != nil {
		return Result{}, fmt.Errorf("not dispatched: %w", err)
	}
	return d.fresh(ctx, date, j, instruction, res)
}

// as is d with the programs that the work of project repo runs with, under its GitHub identity. One that
// has no login is refused: a sandboxed run's token would be another's.
func (d Dispatcher) as(ctx context.Context, repo string) (Dispatcher, error) {
	d.Host = d.Host.For(repo)
	return d, d.Host.LoggedIn(ctx)
}

func (d Dispatcher) store() *record.Store { return &record.Store{Engine: d.Engine} }

// job is what a dispatch starts work on: a ref and its record, if any, or a batch, a record
// with no ref.
type job struct {
	ref  *note.Ref      // nil for a batch
	repo string         // the project, owner/repo
	rec  *record.Record // nil for a ref with none
	back *back          // what a run is sent back with; nil for any other dispatch
	// told is the instruction by whether the agent is sandboxed, in place of a fixed one; nil for none.
	told func(sandboxed bool) string
}

// name names a fresh dispatch's workspace directory, jj workspace and git branch: its ref's
// (vocab.Branch), or a batch's item id.
func (j job) name() string {
	if j.ref == nil {
		return j.rec.ID
	}
	return vocab.Branch(*j.ref)
}

// projectOf is the project ref's work is done in: a GitHub ref's repo, a Linear ref's the repo
// of its record, which a Linear ref must have (ADR 0013). A beadwork ref names its repo, and its
// record, if it has one, must name that project: a private task is dispatched where it lives
// (ADR 0017). A Jira ref's is the project that tracks its Jira project, which its record must name
// (ADR 0034).
func (d Dispatcher) projectOf(ref note.Ref, rec *record.Record) (string, error) {
	if ref.Jira() {
		repo := d.Config.Projects.JiraRepo(ref)
		if rec != nil {
			repo = rec.Repo
		}
		return repo, d.Config.Projects.CheckRepo(ref, repo)
	}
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
		tail := j.publish(*j.ref)
		if sandboxed {
			tail = bookmark(j.name())
		}
		if j.ref.Jira() {
			ticket, err := d.jiraText(ctx, *j.ref, j.repo)
			if err != nil {
				return "", err
			}
			tail = "\n\n" + ticket + tail
		}
		return implement(*j.ref, tail+instructionTail(instruction)), nil
	}
	p, err := j.rec.Prompt()
	if err != nil {
		return "", err
	}
	tickets, err := d.memberTickets(ctx, j)
	if err != nil {
		return "", err
	}
	text := send.Text(p) + tickets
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
	s := send.Sender{Config: d.Config, Meter: d.Meter, Engine: d.Engine, Host: d.Host, Exe: d.Exe, ClosingFlags: d.ClosingFlags, Unattended: d.Unattended}
	var sent send.Sent
	var err error
	p := (*note.Prompt)(nil)
	if rec != nil {
		if p, err = rec.Prompt(); err != nil {
			return Result{}, err
		}
	}
	if p != nil {
		tickets, err := d.sessionTickets(ctx, j)
		if err != nil {
			return Result{}, err
		}
		instruction = strings.TrimSpace(tickets + "\n\n" + instruction)
		if sent, err = s.Claim(ctx, filepath.Join(d.Engine.Repo, d.Engine.Dir), date, rec.ID, instruction, sessionSummary); err != nil {
			return Result{}, err
		}
	} else {
		if ref.Jira() {
			ticket, err := d.jiraText(ctx, *ref, j.repo)
			if err != nil {
				return Result{}, err
			}
			instruction = ticket + instructionTail(instruction)
		}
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
func (d Dispatcher) fresh(ctx context.Context, date string, j job, instruction string, res Result) (_ Result, err error) {
	rec := j.rec
	if rec == nil {
		return Result{}, fmt.Errorf("no record for %s: a fresh dispatch records its agent on one, so item_upsert it first", j.ref)
	}
	mainCheckout := d.Config.Projects.Project(j.repo).Path
	switch {
	case mainCheckout == "":
		return Result{}, fmt.Errorf("neither projects.root nor projects.%q.path is set: a fresh dispatch needs the checkout", j.repo)
	case d.Config.Dispatch.WorkspaceRoot == "":
		return Result{}, errors.New("dispatch.workspace_root is not set")
	}
	// The checkout's name, and its path on a machine whose checkouts are in root.
	checkoutIn := func(root string) (name, ws string) {
		name = j.name()
		// A record whose run was reworked works in the rework's checkout: a dispatch again goes on
		// there.
		if at := checkoutPath(root, j.repo, name+reworkSuffix); rec.WS == at {
			return name + reworkSuffix, at
		}
		return name, checkoutPath(root, j.repo, name)
	}
	// A record that ran before keeps its channel while it has headroom: an unblock goes back to
	// the model that began the work.
	l := &launch{
		id: rec.ID, repo: j.repo, pane: rec.Pane, paneOn: rec.PaneMachine, prevWS: rec.WS, rec: rec,
		tier: rec.Tier, previous: channel.Previous{Model: rec.Model, Harness: rec.Harness},
		unattended: d.Unattended, role: config.RoleImplement,
	}
	if j.back != nil {
		home, err := d.spot(machineOf(d.Config, rec.Machine))
		if err != nil {
			return Result{}, fmt.Errorf("%s: not dispatched: %w", rec.ID, err)
		}
		// Its path, not rec.WS: it is where the agent goes, and what would be made anew.
		_, ws := checkoutIn(home.root)
		if err := home.checkRunCheckout(ctx, ws); err != nil {
			return Result{}, fmt.Errorf("%s: not sent back: %w: dispatch it `fresh` to start over", rec.ID, err)
		}
		// It goes on with the refused run, where that was claimed; any other dispatch starts one anew.
		l.sandboxed, l.goesOn, l.files, l.claimed = true, true, j.back.files, rec.Environment
	}
	// Before the machines' locks, which are not held over a network, and before anything reads trunk. A run
	// that is sent back goes on from where it is.
	var unfetched []string
	if j.back == nil && d.Config.Dispatch.FetchTrunk {
		if why := FetchTrunk(ctx, d.Config, d.Host, j.repo, d.wait); why != "" {
			unfetched = []string{why}
			// A refusal may rest on that trunk.
			defer func() {
				if err != nil {
					err = fmt.Errorf("%w%s%s", err, vocab.RefusalWarning, why)
				}
			}()
		}
		// That may have been long.
		if err := d.unchanged(rec); err != nil {
			return Result{}, err
		}
	}
	at, err := d.place(ctx, j, l.claimed)
	if err != nil {
		return Result{}, err
	}
	release := at.release
	defer func() { release() }() // when nothing was claimed
	l.claimed, l.chosen, l.machine, l.without = at.claimed, at.chosen, at.machine, at.without
	there, err := d.spot(at.machine)
	if err != nil {
		return Result{}, fmt.Errorf("%s: not dispatched: %w", rec.ID, err)
	}
	wsName, ws := checkoutIn(there.root)
	l.ws = ws
	place := d.Config.Place(j.repo, l.claimed)
	// published is Published of the run on a harness: its agent reports, and publishes nothing itself.
	published := func(harness string) bool { return there.away || place.Boxed(harness) }
	// Where the run was, when that is an environment that keeps its checkout itself and the run moves to
	// another: its work there is brought along, and what is left there goes once the run is claimed anew.
	// No run moves between machines, so one on another machine was in none.
	var from *environment.Placed
	if was := PlacedOf(rec, ws); !there.away && rec.WS == ws && environment.Named(was.Claimed) && d.offHost(was) {
		from = &was
	}
	sandboxCheckout, bundled, offHost := "", false, false
	stages, optedOut := d.Config.StagesFor(j.repo), false
	l.check = func(on channel.Resolved) (err error) {
		if err := at.fits(on.HarnessName); err != nil {
			return err
		}
		// The publisher's send-back goes on with a run, under the run lock, as a later stage does:
		// neither is refused at the cap, whose lock is never taken under that one (spec §7). On a
		// machine, its cap takes the place of its environments', and place sees to it.
		if at.machine == "" && !j.back.byPublisher() {
			if release, err = d.admit(ctx, place.Name, rec); err != nil {
				release = func() {}
				return err
			}
		}
		boxed := published(on.HarnessName)
		if offHost = boxed && d.offHost(d.placed(l)); offHost {
			if err := d.untouched(rec, ws, place.Claim(on.HarnessName)); err != nil {
				return fmt.Errorf("%s: not dispatched: %w", rec.ID, err)
			}
			l.kept = workedIn(rec, ws, place.Claim(on.HarnessName))
		}
		if from != nil && from.Claimed == place.Claim(on.HarnessName) {
			from = nil // it stays there
		}
		if boxed && !there.away {
			sandboxCheckout = d.Config.Projects.Project(j.repo).Checkout()
		}
		if sandboxCheckout == config.CheckoutWorkspace {
			env, err := d.Environment.For(environment.Placed{Checkout: environment.Checkout{Repo: j.repo}, Claimed: l.claimed})
			if err != nil {
				return fmt.Errorf("%s: not dispatched: %w", rec.ID, err)
			}
			if a := env.Allows(); !a.SharedStore {
				return fmt.Errorf("%s: not dispatched: %s", rec.ID, cmp.Or(a.NoSharedStore, "its environment cannot share the project's store: use \"clone\""))
			}
		}
		// The marker must be writable before anything is made that it would record.
		if err := (note.Dispatch{Pane: "-", Workspace: ws}).Check(); err != nil {
			return fmt.Errorf("dispatch.workspace_root: %w", err)
		}
		if fi, err := os.Stat(mainCheckout); err != nil || !fi.IsDir() {
			return fmt.Errorf("no checkout of %s at %s: clone it there, or set projects.%q.path", j.repo, mainCheckout, j.repo)
		}
		// The prompt is read here: a private task that cannot be read leaves nothing behind.
		if j.told != nil {
			instruction = j.told(boxed)
		}
		if l.prompt, err = d.prompt(ctx, j, instruction, boxed); err != nil {
			return err
		}
		// So is the opt-out, for the closing: a read after the claim would leave the record at work
		// with an idle agent meanwhile, which refresh takes for a stalled one. An issue that cannot be
		// read did not opt out: lessons nobody uses cost little.
		if boxed && stages.Rework != nil {
			optedOut, _ = OptedOut(ctx, d.Tracker, d.Config.Stages.OptOutLabel, rec, nil)
		}
		return nil
	}
	// made is a checkout this dispatch made, and unclaimed is until the record is claimed, once there is one.
	made, unclaimed := false, false
	madeOver := func(claimed bool) {} // ends the making of ws, once
	defer func() { madeOver(false) }()
	brought := false
	l.prepare = func(on channel.Resolved) (reused bool, err error) {
		if there.away {
			if reused, err = d.awayWorkspace(ctx, there, mainCheckout, ws, wsName); err != nil {
				return false, err
			}
			res.Reused, bundled = reused, reused
			made, unclaimed = !reused, true
			if reused {
				err = d.awayAgain(ctx, there, mainCheckout, ws, j.back.byPublisher())
			}
			return reused, err
		}
		boxed := place.Boxed(on.HarnessName)
		if offHost && !l.kept {
			if madeOver, err = making(ctx, ws); err != nil {
				madeOver = func(bool) {}
				return false, fmt.Errorf("%s: not dispatched: %w", rec.ID, err)
			}
		}
		if reused, err = d.workspace(ctx, j.repo, mainCheckout, ws, wsName, sandboxCheckout); err != nil {
			return false, err
		}
		res.Reused = reused
		made, unclaimed = !reused, true
		// A run starts with no report from the one before, so refresh never takes an earlier report
		// for this run's: an unsandboxed one writes none, and one left would look like its own.
		// One sent back by the publisher may have to be tried again from it: the claim sets it aside.
		if reused && !j.back.byPublisher() {
			if err := removeReport(ws); err != nil {
				return false, fmt.Errorf("removing the previous run's report: %w", err)
			}
		}
		// A clone reused for a sandboxed run cannot fetch: origin's branches go in as a file.
		bundled = reused && boxed && checkout.IsClone(ws)
		switch {
		case offHost:
			err = d.filesOffHost(ctx, l, mainCheckout, bundled, j.back.byPublisher())
		case bundled:
			err = d.placeOriginBundle(ctx, mainCheckout, ws)
		}
		if err != nil {
			return false, fmt.Errorf("bringing origin's branches into the clone: %w", err)
		}
		if from != nil {
			if brought, err = d.bringBack(ctx, *from); err != nil {
				return false, fmt.Errorf("the run's work is in environment %q, which its project left: %w", from.Claimed, err)
			}
		}
		// agy asks about a folder it does not know, and the agent would wait on the answer. A
		// sandboxed one is its environment's to settle, never the host's trust file.
		if on.Harness.TrustFile != "" && !boxed {
			if err := trust.Add(on.Harness.TrustFile, ws); err != nil {
				return false, fmt.Errorf("trusting the checkout in trust_file: %w", err)
			}
		}
		return reused, nil
	}
	var prev []*record.Record
	var claimed *record.Record
	var aside *asideReport // the report a run is sent back by the publisher for
	l.claim = func(a launched) (err error) {
		unclaimed = false // the errors from here say it themselves
		res.Note, err = d.store().Mutate(ctx, date, tool, func(tx *record.Tx) (_ string, err error) {
			was, err := tx.Get(rec.ID)
			if err != nil {
				return "", err
			}
			before, summary, conflicts := was, a.session.summary(), 0
			if j.back.byPublisher() {
				before, summary, conflicts = was.Clone(), j.back.summary, was.ConflictRound+1
				if err := j.back.refresh(was); err != nil {
					return "", err
				}
				if err := tx.Update(was); err != nil {
					return "", err
				}
			}
			// The publisher, who has a run reviewed, takes only a published one; one sent back always is.
			owed := was.NextOwesReview(stages.Review != nil && published(a.Harness), j.back != nil)
			prev, err = tx.Claim(rec.ID, summary, date, func(r *record.Record) {
				r.StartRun()
				r.SetPane(a.Pane, a.PaneMachine) // before ws is set
				r.WorkIn(ws)
				r.Environment, r.Machine = place.Claim(a.Harness), at.machine
				r.ReviewOwed = owed
				r.ConflictRound = conflicts
				if j.back != nil && j.back.review != nil {
					r.DevReview = j.back.review
				}
				r.Model, r.Harness, r.HarnessVersion = a.Model, a.Harness, a.HarnessVersion
				r.Session, r.Account = a.Session, a.Account
				r.Unattended = d.Unattended
				claimed = r
			})
			if err == nil {
				prev[0] = before // what an unclaim puts back
			}
			return "claim " + rec.ID + " for pane " + a.Pane, err
		})
		if err != nil {
			return fmt.Errorf("the agent started in pane %s, workspace %s, but %s is not claimed: %w; it was not prompted",
				a.Pane, ws, rec.ID, err)
		}
		madeOver(true)
		madeOver = func(bool) {}
		release() // the run is counted from here
		release = func() {}
		l.closing = send.Closing(send.Item(rec.ID), res.Path, d.Exe, d.ClosingFlags)
		if published(a.Harness) {
			l.closing = send.ClosingSandboxed() // no worklog tool inside the boundary
			// The run's first report is judged from the record as claimed.
			if (publish.Run{Progress: claimed.Progress(), Stages: stages, OptedOut: optedOut}).WillRework() {
				l.closing += " " + publish.LessonsFormat()
			}
		}
		if bundled {
			l.closing = BundleNote + "\n\n" + l.closing
		}
		// A resumed session has the work already.
		if a.session.resume {
			if l.prompt, err = d.followUp(ctx, j, instruction); err != nil {
				return err
			}
		}
		// Any later worker continuing an unpublished run's reviewed checkout gets the comments
		// still unanswered, keeping their numbers on the record; a review send-back already told them.
		continues := l.goesOn || rec.WS == ws && (res.Reused || l.kept) && !a.line.Fresh
		if from != nil {
			continues = brought
		}
		if continues && published(a.Harness) && (j.back == nil || !j.back.told) {
			if open := unansweredComments(claimed.DevReview); open != "" {
				l.prompt += "\n\n" + open
			}
		}
		// The claim cleared the hash of the report applied, so one still there would be taken for the new
		// run's. It goes last of the claim and before the agent is told: a process that dies between the two
		// leaves a report to judge again, and nobody at work on its commits.
		if j.back.byPublisher() {
			if a.line.SetAside != nil {
				aside = &asideReport{}
				aside.back, err = a.line.SetAside(ctx)
			} else {
				aside, err = there.setAside(ctx, ws)
			}
			if err != nil {
				// One set aside by a command whose answer was lost goes back too.
				err = errors.Join(err, aside.restore(ctx))
				err = fmt.Errorf("setting aside the report %s is sent back for: %w; the agent in pane %s was not prompted", rec.ID, err, a.Pane)
				if uerr := d.store().Unclaim(ctx, date, tool, prev); uerr != nil {
					return fmt.Errorf("%w, and %s is still claimed: %v", err, rec.ID, uerr)
				}
				return err
			}
		}
		return nil
	}

	a, err := d.launch(ctx, l)
	checkoutLeft := "workspace " + ws + " is left in place"
	if there.away {
		checkoutLeft += " on machine " + there.name
	}
	if err != nil && offHost && made {
		// No agent wrote in it, and one left with no claim could not be told from another's (untouched).
		if rerr := os.RemoveAll(ws); rerr != nil {
			checkoutLeft += ": " + rerr.Error()
		} else {
			checkoutLeft = "workspace " + ws + " is removed"
		}
	}
	var kept *Kept
	var untold *unprompted
	switch {
	case errors.As(err, &untold):
		tab := checkoutLeft + ", with its tab, pane " + untold.pane
		// Before the unclaim: a run put back with no report would wait for one nobody writes.
		if rerr := aside.restore(ctx); rerr != nil {
			tab += ", without its report: " + rerr.Error()
		}
		if uerr := d.store().Unclaim(ctx, date, tool, prev); uerr != nil {
			return Result{}, fmt.Errorf("%w; %s, and %s is still claimed: %v", untold.err, tab, rec.ID, uerr)
		}
		return Result{}, fmt.Errorf("%w; %s, and %s is not moved", untold.err, tab, rec.ID)
	case errors.As(err, &kept) && kept.Running():
		return Result{}, fmt.Errorf("%w; dispatch it again once it is idle or done", err)
	case err != nil && unclaimed:
		return Result{}, fmt.Errorf("%w; %s, and %s is not moved", err, checkoutLeft, rec.ID)
	case err != nil:
		return Result{}, err
	}
	res.Workspace, res.Closed, res.To, res.Pane = ws, a.closed, a.to, a.Pane
	res.Model, res.Harness, res.HarnessVersion, res.Warnings = a.Model, a.Harness, a.HarnessVersion, append(unfetched, a.Warnings...)
	aside.discard()
	if from != nil {
		if brought {
			res.Warnings = append(res.Warnings, "the run left environment "+strconv.Quote(from.Claimed)+" with what it had on its branches: anything uncommitted there is gone")
		}
		for _, l := range d.Environment.Remove(*from) {
			res.Warnings = append(res.Warnings, "the run left environment "+strconv.Quote(from.Claimed)+" but "+l)
		}
	}
	return res, nil
}

// stillRunning is an agent before that is working or blocked, so nothing starts in its place.
type stillRunning struct {
	id   string // the record's
	kept *Kept
}

func (e *stillRunning) Error() string {
	return fmt.Sprintf("%s: %s: %s in pane %s is %s", e.id, vocab.WorkerRunning, e.kept.Name, e.kept.Pane, e.kept.Status)
}

func (e *stillRunning) Unwrap() error { return e.kept }

// closePrevious closes the tab of the agent started before on record id, in pane and checkout ws,
// under CloseTab's guards, and returns the tab it closed. A marker with no ws= records a session
// send's pane, never closed. It refuses while that agent is working or blocked (*stillRunning),
// and while its tab stays for any other reason.
func closePrevious(ctx context.Context, c rex.Client, id, pane, ws string) (string, error) {
	if pane == "" || ws == "" {
		return "", nil
	}
	tab, err := CloseTab(ctx, c, c.AgentList, pane, ws)
	var kept *Kept
	switch {
	case errors.As(err, &kept) && kept.Running():
		return "", &stillRunning{id: id, kept: kept}
	case err != nil:
		return "", fmt.Errorf("%s: not dispatched again: %w", id, err)
	}
	return tab, nil
}

// closeNamed closes the tabs of the agents rex lists under a name a fresh dispatch of repo and
// suffix gives (send.IsAgentName), whatever their counter and whatever the item records, under
// CloseTab's guards in ws. It returns the tabs it closed, joined by ", ". It refuses while one
// is working or blocked, naming its pane, and while a tab stays for any other reason.
func (d Dispatcher) closeNamed(ctx context.Context, at spot, id, repo, suffix, ws string) (string, error) {
	c := at.rex
	all, err := c.AgentList(ctx)
	if err != nil {
		return "", err
	}
	var closed []string
	for _, a := range all {
		// The name alone is not enough: another owner's repo of the same name has agents named
		// alike. The agent must also sit in ws or under it. One reporting no cwd cannot be placed,
		// so it does not match; the counter keeps its name apart.
		if a.Name == "" || a.Cwd == "" || !send.IsAgentName(a.Name, repo, suffix) {
			continue
		}
		cwd := a.Cwd
		if !at.away {
			cwd = resolvePath(cwd)
		}
		real, err := at.real(ctx, ws)
		if err != nil {
			return "", err
		}
		if !send.Within(real, cwd) {
			continue
		}
		tab, err := CloseTab(ctx, c, c.AgentList, a.Pane, ws)
		var kept *Kept
		switch {
		case errors.As(err, &kept) && kept.Running():
			return "", fmt.Errorf("%s: %s, by the name this dispatch uses: %s in pane %s is %s; dispatch it again once it is idle or done",
				id, vocab.WorkerRunning, kept.Name, kept.Pane, kept.Status)
		case err != nil:
			return "", fmt.Errorf("%s: not dispatched again: %w", id, err)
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
	if ref.Jira() {
		closes = "a line `" + publish.JiraLine(ref) + "`"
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
