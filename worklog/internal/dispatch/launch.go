package dispatch

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/firefly-engineering/quartermaster/internal/rex"
	"github.com/firefly-engineering/quartermaster/worklog/internal/channel"
	"github.com/firefly-engineering/quartermaster/worklog/internal/checkout"
	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/environment"
	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
	"github.com/firefly-engineering/quartermaster/worklog/internal/sandbox"
	"github.com/firefly-engineering/quartermaster/worklog/internal/send"
)

// launch is one new agent on a run (spec §9.2): what a fresh dispatch, a rework, a review and a
// response each say of theirs. Dispatcher.launch owns the order they share. The hooks may set the
// fields read after them: files, then prompt and closing last of all.
type launch struct {
	id   string // the record's id, for errors
	repo string // the project, owner/repo
	ws   string // the run's checkout, whose name the agent bears
	// claimed is the environment the agent's run was claimed in, as its record keeps it, or the one
	// chosen for a new run. "" is a new run nothing was chosen for, or one whose record does not say: it
	// goes where its project's do (config.Config.Place).
	claimed string
	// chosen says package placement chose where the run works (Dispatcher.place), so what its project
	// needs is not asked again.
	chosen bool
	// machine is the configured machine the agent works on, whose harnesses alone it may start on: ""
	// is this one with no name, or a reviewer's, and leaves them all.
	machine string
	// without is what machine declares and lacks, to why: the agent may not start on a harness among them. Nil
	// is not asked yet, as for a stage that goes on where its run is, and launch asks.
	without map[string]string
	// pane is the pane of the agent before, started in prevWS, whose tab closes first; "" for
	// either is none. paneOn is the machine it is on, as its record keeps it.
	pane, prevWS, paneOn string
	// workers is, for a reviewer, the machine the checkout prevWS is on, where the run's own agents are.
	workers string
	// tier and previous pick the channel; sandboxed leaves only the sandboxed ones to pick from, as
	// a known environment with a boundary does.
	tier      string
	previous  channel.Previous
	sandboxed bool
	// unattended puts the role's prefix on the tab's label.
	unattended bool
	role       config.Role
	// rec is the record whose session the agent may resume; nil always starts a new one.
	rec *record.Record
	// review is true for a reviewer, which only reads the checkout, and works in the run's
	// reviewer's environment (environment.Environments.Reviewer), in a directory of its own there.
	review bool
	// readOnly are directories the agent may read beside its checkout.
	readOnly []string
	// files are what the agent's environment gives it (environment.Run.Files).
	files map[string][]byte
	// goesOn is an agent that goes on with the run's work, which its environment must still have.
	goesOn bool
	// kept is an agent whose run has worked in its environment, which may still have that work, even if
	// the checkout on the host had to be made anew.
	kept bool
	// prompt is what the agent is told, in its unattended form, and closing the paragraphs after
	// it, as written; "" for none.
	prompt, closing string

	// check may refuse the channel, before anything is closed or made; nil refuses none.
	check func(on channel.Resolved) error
	// prepare makes the checkout, or what else the agent starts on, once the tabs of the agents
	// before are closed; reused says the checkout was there already. Nil has nothing to make.
	prepare func(on channel.Resolved) (reused bool, err error)
	// claim records the agent, which has started and was told nothing yet; nil records nothing.
	claim func(a launched) error
}

// launched is the agent a launch started.
type launched struct {
	Started
	session session
	to      string             // the label of the project's workspace
	closed  string             // the tabs closed first, joined by ", "
	line    environment.Launch // a sandboxed agent's
}

// unprompted is an agent that started and did not take its prompt.
type unprompted struct {
	pane string
	err  error
}

func (u *unprompted) Error() string {
	return fmt.Sprintf("%v; the agent's tab, pane %s, is left in place", u.err, u.pane)
}

func (u *unprompted) Unwrap() error { return u.err }

// launch starts l's agent. In order: what its machine lacks, when that was not asked, the channel, whether its environment can take it (Unfit), its
// preflight, whether it is ready for the project (environment.NotReadyError) and l.check, which refuse
// before anything is closed or made; the tabs of the agents before, under CloseTab's guards; the project's workspace and the agent's name, which
// the close may have freed; l.prepare; the agent, in its environment, given its files, when the run
// is sandboxed or on another machine; l.claim; the prompt. Everything of the agent's is made on the
// machine it works on (spot), and its tab opened there. An *unprompted error is a prompt that was not
// taken. What the environment made for an agent that is not told its work is undone.
func (d Dispatcher) launch(ctx context.Context, l *launch) (_ launched, err error) {
	var none launched
	project := d.Config.Projects.Project(l.repo)
	switch {
	case project.Path == "":
		return none, fmt.Errorf("the checkout of %s is not known", l.repo)
	case d.Host.Rex.Run == nil:
		return none, errors.New("rex not found on PATH")
	}
	at, err := d.spot(l.machine)
	if err != nil {
		return none, fmt.Errorf("%s: not dispatched: %w", l.id, err)
	}
	if at.away { // where its checkout would be, before anything is closed or made there
		if _, err := sandbox.RunNames(d.Config, at.name, CheckoutAt(l.ws)); err != nil {
			return none, fmt.Errorf("%s: not dispatched: %w", l.id, err)
		}
	}
	// A reviewer only reads, always in a local playpen, so what its project needs of an environment
	// is not asked of it (ADR 0032). Nor is it of a claimed run's agent: the project may have moved for
	// a need it has since, and the run goes on where it is.
	place := d.Config.Place(l.repo, l.claimed)
	fit := func(harness string) (err error) {
		switch {
		case l.review:
			return nil
		case l.claimed == "" && !l.chosen:
			err = Unfit(d.Config, d.Environment, l.repo, harness)
		case place.Named():
			err = configured(d.Config, place.Name)
		}
		if err != nil {
			return fmt.Errorf("%s: not dispatched: %w", l.id, err)
		}
		return nil
	}
	// A place that is known is asked before the channel is picked, any other once its harness is.
	if place.Name != "" {
		if err := fit(""); err != nil {
			return none, err
		}
	}
	cfg, needs, can := d.Config, "a channel", place.CanBox
	if l.review {
		can = place.CanReview
	}
	// An environment that is known decides for every harness, so none need be known yet.
	// A later stage on another machine's bare host is in no boundary all the same.
	inside := place.Name != "" && place.Boxed("")
	// A new run of a project with an identity, which place refused if it could only be unsandboxed.
	mustBox := !l.sandboxed && d.Config.NewRuns(l.repo).Bounded
	if inside || mustBox || l.sandboxed && !at.away {
		cfg.Models, needs = modelsOn(cfg, can), "a sandboxed channel"
	}
	if l.machine != "" {
		if l.without == nil {
			in := ""
			if l.sandboxed || at.away {
				in = l.claimed
			}
			found := d.probe(ctx, l.machine, l.repo, in)
			if found.Silent != nil {
				return none, fmt.Errorf("%s: not dispatched: machine %s: %w", l.id, l.machine, found.Silent)
			}
			l.without = found.Missing
		}
		kind := config.KindHost
		if inside {
			kind = cmp.Or(place.Kind(""), config.KindPlaypen)
		}
		has := cfg.Candidate(l.machine).HarnessesIn(kind)
		cfg.Models = modelsOn(cfg, func(harness string) bool {
			return slices.Contains(has, harness) && l.without[harness] == ""
		})
		needs += " on a harness of machine " + l.machine
	}
	on, err := channel.Resolver{Config: cfg, Meter: d.Meter}.Tier(ctx, l.repo, l.tier, l.previous)
	if err != nil {
		return none, fmt.Errorf("%s: the agent needs %s to start on: %w", l.id, needs, err)
	}
	harness := on.Harness
	boxed := l.review || place.Boxed(on.HarnessName)
	switch {
	case at.away && boxed && d.Config.Environment[place.Name].Kind == config.KindVM:
		return none, fmt.Errorf("%s: not dispatched: machine %q: %w", l.id, at.name, ErrElsewhere)
	case l.sandboxed && !boxed && !at.away:
		return none, fmt.Errorf("%s: the channel %s is not sandboxed", l.id, on)
	}
	if place.Name == "" {
		if err := fit(on.HarnessName); err != nil {
			return none, err
		}
	}
	run := d.placed(l)
	var env environment.Environment // a published run's
	if boxed || at.away {
		if d.Environment == nil {
			return none, fmt.Errorf("%s: not dispatched: no environment to start its agent in", l.id)
		}
		of := d.Environment.For
		if l.review {
			of = d.Environment.Reviewer
		}
		if env, err = of(run); err != nil {
			return none, fmt.Errorf("%s: not dispatched: %w", l.id, err)
		}
		if lacks := env.Preflight(ctx, on.HarnessName)[0].Failures; len(lacks) > 0 {
			return none, fmt.Errorf("%s: not dispatched, the sandbox preflight fails:\n%s", l.id, strings.Join(lacks, "\n"))
		}
		if why := PreflightIdentity(d.Host.Identity, d.Host.Env); why != "" && !l.review { // a reviewer is given no GitHub token
			return none, fmt.Errorf("%s: not dispatched, the sandbox preflight fails:\n%s", l.id, why)
		}
		// Before l.check, so before the cap (Dispatcher.admit): bosun takes a refusal at the cap to
		// say that this one passed.
		if err := env.ReadyFor(ctx, run.Checkout, on.HarnessName); err != nil {
			return none, fmt.Errorf("%s: not dispatched: %w", l.id, err)
		}
	}
	if l.check != nil {
		if err := l.check(on); err != nil {
			return none, err
		}
	}

	// Two agents never write in one checkout. The pane is only one way to find the agent before: a
	// record whose marker was lost has none. Rex knows it by the name this launch is about to give.
	_, repo, name := SplitCheckout(l.ws)
	suffix := agentSuffix(name)
	before, err := d.spot(l.paneOn)
	if err != nil {
		return none, fmt.Errorf("%s: not dispatched: %w", l.id, err)
	}
	previous, err := closePrevious(ctx, before.rex, l.id, l.pane, l.prevWS)
	if err != nil {
		return none, err
	}
	works, ws := at, l.ws
	if l.review {
		ws = l.prevWS
		if works, err = d.spot(l.workers); err != nil {
			return none, fmt.Errorf("%s: not dispatched: %w", l.id, err)
		}
	}
	named, err := d.closeNamed(ctx, works, l.id, repo, suffix, ws)
	if err != nil {
		return none, err
	}
	out := launched{closed: previous}
	if named != "" {
		out.closed = strings.TrimPrefix(previous+", "+named, ", ")
	}

	// The project's workspace, created when it has none, goes before the checkout is made.
	c := at.rex
	var space send.Workspace
	if at.away {
		space, err = send.WorkspaceElsewhere(ctx, c, d.Config.Projects, l.repo)
	} else {
		space, err = send.ProjectWorkspace(ctx, c, d.Config.Projects, l.repo)
	}
	if err != nil {
		return none, err
	}
	// Naming the agent only reads, after the close that frees the name. Another agent may take
	// the name before this one starts: nothing here guards that race.
	taken, err := agentNames(ctx, c)
	if err != nil {
		return none, err
	}
	agent := send.AgentName(repo, suffix, taken)
	label := agent
	if l.unattended {
		label = send.UnattendedTabLabel(d.Config.Dispatch, l.role, label)
	}

	reused := false
	if l.prepare != nil {
		if reused, err = l.prepare(on); err != nil {
			return none, err
		}
	}

	// A claude or antigravity worker's session is resumed, or a new one started to resume later.
	// A reviewer has none: no later agent goes on with it.
	cwd, s := l.ws, session{}
	if !l.review {
		rec := l.rec
		if rec == nil {
			rec = &record.Record{}
		}
		s = newSession(rec, on, l.ws, reused)
	}

	// A sandboxed run's agent starts through its environment, its program and arguments last on the
	// launch line. The environment is told once the agent has reported its first status and is claimed.
	args := on.Argv()
	started := func() []string { return nil }
	defer func() { started() }()
	// An environment's refusal is a line on a screen rex sees as an agent not started yet: it ends
	// the wait.
	var over []func([]byte) error
	var line environment.Launch
	past := environment.PastKept
	switch {
	case l.goesOn:
		past = environment.PastNeeded
	case !reused && !l.kept:
		past = environment.PastNone
	}
	prepare := func() error {
		r := environment.Run{
			Checkout: run.Checkout,
			Harness:  on.HarnessName, Args: on.SandboxArgv(), Review: l.review, ReadOnly: l.readOnly, Files: l.files,
			// A clone kept from before the project's mode changed shares nothing.
			Shared: !at.away && project.Checkout() == config.CheckoutWorkspace && !checkout.IsClone(l.ws),
			Past:   past,
		}
		if at.away && !boxed { // all its launch says is in what the tab runs
			r.Args = s.argv(on.Argv())
		}
		next, err := env.Prepare(ctx, r)
		if err != nil {
			return err // line stays, to be undone
		}
		line = next
		if line.Started != nil {
			started = line.Started
		}
		if line.Refused != nil {
			over = []func([]byte) error{line.Refused}
		}
		cwd, harness.Command, args = line.Dir, line.Argv[0], line.Argv[1:]
		return nil
	}
	defer func() {
		if err != nil && line.Undo != nil {
			if uerr := line.Undo(ctx); uerr != nil {
				err = fmt.Errorf("%w; what was made for the agent is left: %w", err, uerr)
			}
		}
	}()
	// Read the harness version before preparing or starting the agent when the harness runs on
	// the machine (host or playpen), so a slow --version does not extend the unclaimed window
	// after start(). VM and container environments read theirs inside Prepare.
	var harnessVersion string
	if !l.review {
		if kind := place.Kind(on.HarnessName); kind != config.KindVM && kind != config.KindContainer {
			prog := on.Harness.Program()
			if boxed {
				prog, _ = d.Config.Sandboxed(at.name, on.HarnessName)
			}
			harnessVersion = environment.HarnessVersion(ctx, at.m, on.Harness.Kind, prog)
		}
	}
	if env != nil {
		if err := prepare(); err != nil {
			return none, err
		}
	}
	start := func() (string, error) {
		argv := args
		if !line.Whole {
			argv = s.argv(args)
		}
		return send.Start(ctx, c, harness, argv, space.ID, cwd, agent, label, over...)
	}
	pane, err := start()
	// A session that cannot be resumed gets a new agent, once, in its place; a refused launch
	// would be refused again, and an agent that started and is reporting but did not settle is
	// a slow start, not a lost session. Its tab is closed first, so two agents never write in one
	// checkout.
	var gave *send.GivenUp
	var notSettled *rex.NotSettledError
	if s.resume && errors.As(err, &gave) && gave.Left == nil && !errors.Is(err, environment.ErrRefused) && !errors.As(err, &notSettled) && ctx.Err() == nil {
		s = s.lost()
		err = nil
		switch {
		case line.Whole: // its arguments are in what Prepare made
			err = prepare()
		case line.Renew != nil:
			err = line.Renew(ctx)
		}
		if err == nil {
			pane, err = start()
		}
	}
	var notStarted *rex.NotStartedError
	if line.UnseenHint != "" && errors.As(err, &notStarted) {
		err = fmt.Errorf("%w; %s", err, line.UnseenHint)
	}
	if err != nil {
		return none, err // what was made is undone first, then started is called
	}

	out.Started = Started{Pane: pane, Model: on.Model, Harness: on.HarnessName, HarnessVersion: cmp.Or(line.HarnessVersion, harnessVersion), Session: s.id, Account: s.account}
	if at.away {
		out.PaneMachine = at.name
	}
	if w := on.Warning(); w != "" {
		out.Warnings = []string{w}
	}
	out.Warnings = append(out.Warnings, line.Warnings...)
	out.session, out.to, out.line = s, space.Label, line
	// The agent is idle, with nothing to work on: the claim goes to disk before it is told.
	if l.claim != nil {
		if err := l.claim(out); err != nil {
			return none, err
		}
	}
	out.Warnings = append(out.Warnings, started()...) // not before the claim: a run that nobody claimed and nobody holds is swept (environment.Sweeper)
	// It is a new agent nobody types into.
	prompt := harness.UnattendedPrompt(l.prompt)
	if l.closing != "" {
		prompt += "\n\n" + l.closing
	}
	if err := c.AgentPrompt(ctx, pane, prompt); err != nil {
		return none, &unprompted{pane: pane, err: err}
	}
	return out, nil
}

// placed is where l's agent works, as its environment is found by.
func (d Dispatcher) placed(l *launch) environment.Placed {
	return environment.Placed{Checkout: CheckoutAt(l.ws), Claimed: l.claimed, Machine: l.machine}
}

// offHost reports whether the environment of the run in c keeps its checkout itself (Allows.OffHost).
func (d Dispatcher) offHost(c environment.Placed) bool {
	if d.Environment == nil {
		return false
	}
	env, err := d.Environment.For(c)
	return err == nil && env.Allows().OffHost
}

// modelsOn is cfg's models with only their channels whose harness can take the agent, as can says. Every model stays, so the ranks hold; one left with none has nothing to resolve to.
func modelsOn(cfg config.Config, can func(harness string) bool) []config.Model {
	out := make([]config.Model, len(cfg.Models))
	for i, m := range cfg.Models {
		out[i] = config.Model{Name: m.Name}
		for _, ch := range m.Channels {
			if can(ch.Harness) {
				out[i].Channels = append(out[i].Channels, ch)
			}
		}
	}
	return out
}
