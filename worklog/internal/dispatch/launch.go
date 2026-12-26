package dispatch

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/firefly-engineering/quartermaster/worklog/internal/channel"
	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
	"github.com/firefly-engineering/quartermaster/worklog/internal/sandbox"
	"github.com/firefly-engineering/quartermaster/worklog/internal/send"
)

// launch is one new agent on a run (spec §9.2): what a fresh dispatch, a rework, a review and a
// response each say of theirs. Dispatcher.launch owns the order they share. The hooks may set the
// fields read after them: prompt and closing last of all.
type launch struct {
	id   string // the record's id, for errors
	repo string // the project, owner/repo
	ws   string // the run's checkout, whose name the agent bears
	// pane is the pane of the agent before, started in prevWS, whose tab closes first; "" for
	// either is none.
	pane, prevWS string
	// tier and previous pick the channel; sandboxed leaves only the sandboxed ones to pick from.
	tier      string
	previous  channel.Previous
	sandboxed bool
	// unattended puts the role's prefix on the tab's label.
	unattended bool
	role       config.Role
	// rec is the record whose session the agent may resume; nil always starts a new one.
	rec *record.Record
	// review is the directory a reviewer starts in, in place of the checkout, which it only
	// reads; "" for any other agent.
	review string
	// readOnly are directories the agent may read beside its checkout.
	readOnly []string
	// files are written into the checkout before the agent starts, and one with nil content is
	// removed from it (writeInto).
	files map[string][]byte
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
	to      string // the label of the project's workspace
	closed  string // the tabs closed first, joined by ", "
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

// launch starts l's agent. In order: the channel, its preflight and l.check, which refuse before
// anything is closed or made; the tabs of the agents before, under CloseTab's guards; the
// project's workspace and the agent's name, which the close may have freed; l.prepare and the
// files; the agent, sandboxed when its harness is; l.claim; the prompt. An *unprompted error is a
// prompt that was not taken.
func (d Dispatcher) launch(ctx context.Context, l *launch) (launched, error) {
	var none launched
	project := d.Config.Projects.Project(l.repo)
	switch {
	case project.Path == "":
		return none, fmt.Errorf("the checkout of %s is not known", l.repo)
	case d.Host.Rex.Run == nil:
		return none, errors.New("rex not found on PATH")
	}
	cfg, needs := d.Config, "a channel"
	if l.sandboxed {
		cfg.Models, needs = sandboxedModels(cfg), "a sandboxed channel"
	}
	on, err := channel.Resolver{Config: cfg, Meter: d.Meter}.Tier(ctx, l.repo, l.tier, l.previous)
	if err != nil {
		return none, fmt.Errorf("%s: the agent needs %s to start on: %w", l.id, needs, err)
	}
	harness := on.Harness
	boxed := harness.Sandbox != ""
	if l.sandboxed && !boxed {
		return none, fmt.Errorf("%s: the channel %s is not sandboxed", l.id, on)
	}
	if lacks, _ := sandbox.Preflight(d.Config, d.Sandbox.Host.Env, on.HarnessName); len(lacks) > 0 {
		return none, fmt.Errorf("%s: not dispatched, the sandbox preflight fails:\n%s", l.id, strings.Join(lacks, "\n"))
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
	previous, err := d.closePrevious(ctx, l.id, l.pane, l.prevWS)
	if err != nil {
		return none, err
	}
	named, err := d.closeNamed(ctx, l.id, repo, suffix, l.ws)
	if err != nil {
		return none, err
	}
	out := launched{closed: previous}
	if named != "" {
		out.closed = strings.TrimPrefix(previous+", "+named, ", ")
	}

	// The project's workspace, created when it has none, goes before the checkout is made.
	c := d.client()
	space, _, err := send.ProjectWorkspace(ctx, c, d.Config.Projects, l.repo)
	if err != nil {
		return none, err
	}
	// Naming the agent only reads, after the close that frees the name. Another agent may take
	// the name before this one starts: nothing here guards that race.
	taken, err := d.agentNames(ctx)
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
	if len(l.files) > 0 {
		if err := writeInto(l.ws, l.files); err != nil {
			return none, err
		}
	}

	// A claude or antigravity worker's session is resumed, or a new one started to resume later.
	// A reviewer has none: no later agent goes on with it.
	cwd, s := l.ws, session{}
	if l.review != "" {
		cwd = l.review
	} else {
		rec := l.rec
		if rec == nil {
			rec = &record.Record{}
		}
		s = newSession(rec, on, l.ws, reused)
	}

	// A sandboxed harness starts through playpen, its program and arguments after playpen's. Its
	// profile's launch lock is held until the agent has reported its first status.
	args := on.Argv()
	release := func() {}
	defer func() { release() }()
	// playpen refuses with one line and exits, which rex sees as an agent not started yet: its
	// line on the screen ends the wait.
	var over []func([]byte) error
	if boxed {
		run := sandbox.Run{
			Repo: l.repo, Project: project.Path, Checkout: l.ws, Name: name, Review: l.review, ReadOnly: l.readOnly,
			// A clone kept from before the project's mode changed shares nothing.
			Shared:  project.Checkout() == config.CheckoutWorkspace && !IsClone(l.ws),
			Program: harness.SandboxProgram(), Args: on.SandboxArgv(), Account: d.Config.Account[harness.AccountName()],
			Kind: harness.Kind, Harness: on.HarnessName, AccountName: harness.AccountName(), Toolchain: harness.SandboxToolchain,
			Devshells: d.Config.DevshellRefs(l.repo), Library: d.Config.SandboxDevshell,
		}
		unlock, err := d.Sandbox.Lock(ctx, run)
		if err != nil {
			return none, fmt.Errorf("sandboxing the run: %w", err)
		}
		release = sync.OnceFunc(unlock)
		argv, err := d.Sandbox.Prepare(ctx, run)
		if err != nil {
			return none, fmt.Errorf("sandboxing the run: %w", err)
		}
		harness.Command, args = argv[0], argv[1:]
		over = append(over, refused)
	}
	start := func() (string, error) {
		return send.Start(ctx, c, harness, s.argv(args), space.ID, cwd, agent, label, over...)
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
		return none, err
	}

	out.Started = Started{Pane: pane, Model: on.Model, Harness: on.HarnessName, Session: s.id, Account: s.account}
	if w := on.Warning(); w != "" {
		out.Warnings = []string{w}
	}
	out.session, out.to = s, space.Label
	// The agent is idle, with nothing to work on: the claim goes to disk before it is told.
	if l.claim != nil {
		if err := l.claim(out); err != nil {
			return none, err
		}
	}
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

// sandboxedModels is cfg's models with only their channels on a sandboxed harness. Every model
// stays, so the ranks hold; one left with none has nothing to resolve to.
func sandboxedModels(cfg config.Config) []config.Model {
	out := make([]config.Model, len(cfg.Models))
	for i, m := range cfg.Models {
		out[i] = config.Model{Name: m.Name}
		for _, ch := range m.Channels {
			if cfg.Sandboxed(ch) {
				out[i].Channels = append(out[i].Channels, ch)
			}
		}
	}
	return out
}
