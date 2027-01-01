package sandbox

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"path"
	"path/filepath"
	"sync"

	"github.com/firefly-engineering/quartermaster/internal/vocab"
	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/environment"
	"github.com/firefly-engineering/quartermaster/worklog/internal/hosttools"
	"github.com/firefly-engineering/quartermaster/worklog/internal/machine"
	"github.com/firefly-engineering/quartermaster/worklog/internal/publish"
)

// Paths is where playpen's environment finds its programs and keeps its state, as Playpen's
// fields of the same names have them.
type Paths struct {
	Exe, Nix          string
	Dir, Agents, Home string
	System            string
}

// New is playpen's environment (ADR 0032) for cfg's projects that name none, and for the reviewers of
// those whose environment is no playpen, on host's programs.
func New(cfg config.Config, host hosttools.Tools, at Paths) environment.Environment {
	return newBoundary(cfg, host, at, cfg.Playpen.Command)
}

func newBoundary(cfg config.Config, host hosttools.Tools, at Paths, command string) boundary {
	return boundary{cfg: cfg, command: command, p: Playpen{Exe: at.Exe, Nix: at.Nix, Host: host, Dir: at.Dir, Agents: at.Agents, Home: at.Home, System: at.System}}
}

// boundaryOn is the playpen, called by command, of the runs on the machine of bare. Its state is in that
// machine's directory, and what is not known here is asked of the machine (boundary.known). here is where this
// machine's keeps its state, for the locks, as launches of one profile take turns whatever their machines, and
// for when the runs' tokens expire.
func boundaryOn(bare away, here Paths, command string) boundary {
	b := boundary{cfg: bare.cfg, command: command, on: bare.name, temp: bare.temp,
		p: Playpen{Host: bare.host, Machine: bare.m, Local: here.Dir, Home: here.Home}}
	if root := bare.cfg.Machine[bare.name].WorkspaceRoot; root != "" {
		b.p.Dir = path.Join(root, playpenDir)
	}
	return b
}

// Environments are cfg's environments: playpen's for the projects that name none, and one for each
// [environment.<name>] of kind playpen, container (contained.go) or host. One of kind vm is not among them: package
// vm's are for the caller to add. at is where playpen's finds its programs, given its command. machines are the
// configured machines that are not this one, by name, and temp a directory for what is collected from them.
func Environments(cfg config.Config, host hosttools.Tools, at func(command string) Paths, machines map[string]machine.Machine, temp string) environment.Set {
	out := environment.Set{Default: New(cfg, host, at(cfg.Playpen.Command)), ByName: map[string]environment.Environment{},
		Name: func(repo, claimed string) string { return cfg.Place(repo, claimed).Name }, Reviews: cfg.ReviewEnvironment,
		Away: cfg.Elsewhere, Elsewhere: map[string]environment.There{}}
	for name, m := range machines {
		bare := away{cfg: cfg, name: name, m: m, host: host, temp: temp}
		playpen := func(env string) boundary {
			command := cfg.PlaypenOn(name, env)
			return boundaryOn(bare, at(command), command)
		}
		there := environment.There{Host: bare, Playpen: playpen(""), ByName: map[string]environment.Environment{}}
		for env, e := range cfg.Environment {
			switch e.Kind {
			case config.KindPlaypen:
				there.ByName[env] = playpen(env)
			case config.KindContainer:
				there.ByName[env] = playpen(env).asContainer(env)
			case config.KindHost:
				there.ByName[env] = bare
			}
		}
		out.Elsewhere[name] = there
	}
	for name, e := range cfg.Environment {
		switch e.Kind {
		case config.KindPlaypen, config.KindContainer:
			command := cfg.PlaypenCommand(name)
			b := newBoundary(cfg, host, at(command), command)
			if e.Kind == config.KindContainer {
				b = b.asContainer(name)
			}
			out.ByName[name] = b
		case config.KindHost:
			out.ByName[name] = unbounded{out.Default}
		}
	}
	return out
}

// unbounded is the host as an environment.Environment: an agent in it starts with nothing prepared.
// Its checkouts are directories on this disk, as playpen's are, so they are collected as playpen's:
// one may be left from before its project named the host.
type unbounded struct{ environment.Environment }

// Allows implements environment.Environment.
func (unbounded) Allows() environment.Allows { return environment.Host }

// Preflight implements environment.Environment.
func (unbounded) Preflight(_ context.Context, harnesses ...string) []environment.Readiness {
	return make([]environment.Readiness, len(harnesses))
}

// ReadyFor implements environment.Environment: the host is as it is.
func (unbounded) ReadyFor(context.Context, environment.Checkout, string) error { return nil }

// Prepare implements environment.Environment. No launch asks it: an agent on the host is started as
// it is.
func (unbounded) Prepare(context.Context, environment.Run) (environment.Launch, error) {
	return environment.Launch{}, errors.New("the host has no boundary to prepare a run in")
}

// Rest implements environment.Environment: the host holds nothing for a run.
func (unbounded) Rest(context.Context, environment.Checkout, environment.Reading) error { return nil }

// Remove implements environment.Environment: the host keeps nothing of a run. What a playpen kept of
// one from before its project named the host goes with the default playpen, its reviewer's
// environment, which keeps its state where every playpen does.
func (unbounded) Remove(environment.Checkout) []string { return nil }

// boundary is Playpen as an environment.Environment: it finds in cfg what a Run needs of the
// configuration.
type boundary struct {
	cfg     config.Config
	command string // its playpen executable, as configured
	p       Playpen
	// on is the name in cfg of p.Machine, "" with none, and temp a directory of this machine for what is on
	// its way from there; "" is p.Local.
	on, temp  string
	container *containerEnv // set for an environment of kind container
}

// there is where b's runs are on its machine, another than this one, and how their work comes back: as
// that of the runs on its bare host, whose checkouts are in the same places.
func (b boundary) there() away {
	return away{cfg: b.cfg, name: b.on, m: b.p.Machine, host: b.p.Host, temp: cmp.Or(b.temp, b.p.Local)}
}

// known is b with what only its machine can say of where the runs work there: playpen's directory of agent
// states, as playpen derives it, and the nix system.
func (b boundary) known(ctx context.Context) (boundary, error) {
	if b.p.Agents != "" && b.p.System != "" {
		return b, nil
	}
	facts, err := machine.FactsOf(ctx, b.p.Machine)
	if err != nil {
		return b, err
	}
	b.p.Agents = cmp.Or(b.p.Agents, path.Join(facts.State, "playpen", "agents"))
	b.p.System = cmp.Or(b.p.System, facts.System)
	return b, nil
}

// located is known with the paths there of playpen and nix.
func (b boundary) located(ctx context.Context) (boundary, error) {
	b, err := b.known(ctx)
	if err != nil {
		return b, err
	}
	for name, at := range map[string]*string{b.command: &b.p.Exe, "nix": &b.p.Nix} {
		if *at != "" || name == "nix" && b.container != nil { // a container's nix is its own
			continue
		}
		if *at, err = machine.LookPath(ctx, b.p.Machine, name, nil); err != nil {
			return b, err
		}
	}
	return b, nil
}

// noNix reports whether b's machine has a table that does not declare nix, which is then not asked what a program needs.
func (b boundary) noNix() bool {
	name := cmp.Or(b.on, b.cfg.MainMachine())
	return name != "" && !b.cfg.Declares(name, environment.NeedNix)
}

// noStoreThere is why no run on another machine is a workspace of its project's.
const noStoreThere = "a run on another machine cannot share the project's store"

// Allows implements environment.Environment. Playpen confines what an agent can read, write and
// authenticate as, never the network; the nix daemon is outside its reach (ADR 0025). A container has a daemon of its own.
func (b boundary) Allows() environment.Allows {
	if b.container != nil {
		return environment.Allows{Nix: true, Network: environment.NetworkOpen, NoSharedStore: "a container is given the run's checkout alone"}
	}
	a := environment.Allows{Network: environment.NetworkOpen, SharedStore: true}
	if b.p.Machine != nil {
		a.SharedStore, a.NoSharedStore = false, noStoreThere
		return a
	}
	if err := b.p.CheckShared(); err != nil {
		a.SharedStore, a.NoSharedStore = false, err.Error()
	}
	return a
}

// Preflight implements environment.Environment: the lines of lacks, the state directories, without
// which there is nowhere for a run's policy, nor for a reviewer, and the harness's toolchain on a machine that
// declares it, this one only when there is another: a config with no other machine is checked as it was.
func (b boundary) Preflight(ctx context.Context, harnesses ...string) []environment.Readiness {
	if b.container != nil {
		return b.preflightContained(ctx, harnesses)
	}
	if b.p.Machine != nil {
		return b.preflightThere(ctx, harnesses)
	}
	out := make([]environment.Readiness, len(harnesses))
	here := b.programsHere(ctx)
	for i, harness := range harnesses {
		if !b.cfg.Boxable(harness) {
			continue
		}
		failures, warnings := lacks(b.cfg, b.command, "", harness, here, here)
		if b.p.Dir == "" || b.p.Agents == "" {
			failures = append(failures, fmt.Sprintf("harness %s: %v", harness, errNoState))
		}
		if name := b.cfg.MainMachine(); len(b.cfg.Machine) > 1 && b.cfg.Declares(name, harness, config.KindPlaypen) {
			toolchain, err := b.lacksToolchain(ctx, name, harness)
			if err != nil {
				toolchain = []string{fmt.Sprintf("harness %s: %v", harness, err)}
			}
			failures = append(failures, toolchain...)
		}
		out[i] = environment.Readiness{Failures: failures, Warnings: warnings}
	}
	return out
}

// preflightThere is Preflight for the runs on another machine: a launch's programs and the state
// directories are looked for there, and the minters here, where they run. What the harnesses share is
// looked at once.
func (b boundary) preflightThere(ctx context.Context, harnesses []string) []environment.Readiness {
	out := make([]environment.Readiness, len(harnesses))
	boxable := map[int]string{}
	names := []string{"nix", b.command}
	for i, h := range harnesses {
		if b.cfg.Boxable(h) {
			if err := b.cfg.CanGoElsewhere(h, config.KindPlaypen); err != nil {
				out[i].Failures = []string{err.Error()}
				continue
			}
			boxable[i] = h
			program, _ := b.cfg.Sandboxed(b.on, h)
			names = append(names, program)
			for _, s := range playpenScripts(b.cfg.Harness[h].Kind) {
				names = append(names, s.interpreter)
			}
		}
	}
	if len(boxable) == 0 {
		return out
	}
	a := b.there()
	err := a.within(ctx, machine.StepWait, func(ctx context.Context) error {
		launch, err := b.programsOn(ctx, names)
		if err != nil {
			return err
		}
		b, err := b.known(ctx)
		if err != nil {
			return err
		}
		state, err := b.p.lacksState(ctx)
		if err != nil {
			return err
		}
		here := b.programsHere(ctx)
		for i, h := range boxable {
			failures, warnings := lacks(b.cfg, b.command, b.on, h, launch, here)
			toolchain, err := b.lacksToolchain(ctx, b.on, h)
			if err != nil {
				return err
			}
			failures = append(failures, toolchain...)
			if state != "" {
				failures = append(failures, fmt.Sprintf("harness %s: %s", h, state))
			}
			out[i] = environment.Readiness{Failures: failures, Warnings: warnings}
		}
		return ctx.Err() // a program that could not be read for that is not what it lacks
	})
	if err != nil {
		for i, h := range boxable {
			out[i] = environment.Readiness{Failures: []string{fmt.Sprintf("harness %s: %v", h, a.said(err))}}
		}
	}
	return out
}

// lacksToolchain is a line for each path of harness's sandbox_toolchain that is not there on b's machine, the
// one called name.
func (b boundary) lacksToolchain(ctx context.Context, name, harness string) ([]string, error) {
	_, toolchain := b.cfg.Sandboxed(name, harness)
	found, err := machine.Look(ctx, b.p.machine(), toolchain...)
	if err != nil {
		return nil, err
	}
	var out []string
	for i, f := range found {
		if !f.Leads() {
			out = append(out, fmt.Sprintf("harness %s: sandbox_toolchain path %s does not exist on machine %s", harness, toolchain[i], name))
		}
	}
	return out, nil
}

// lacksState is why p's state directories on its machine will not do, "" when they will: one that is not
// there is made by Prepare.
func (p Playpen) lacksState(ctx context.Context) (string, error) {
	if p.Dir == "" || p.Agents == "" || p.Local == "" {
		return errNoState.Error(), nil
	}
	dirs := []string{p.Dir, p.Agents}
	found, err := machine.Look(ctx, p.machine(), dirs...)
	if err != nil {
		return "", err
	}
	for i, f := range found {
		if f.Exists() && !f.Dir {
			return fmt.Sprintf("the sandbox's state directory %s is not a directory there", dirs[i]), nil
		}
	}
	return "", nil
}

// errNoState is a playpen with nowhere to keep a run's policy.
var errNoState = errors.New("no state directory for the sandbox's policy: set HOME or XDG_STATE_HOME")

// ReadyFor implements environment.Environment: what a playpen on this machine lacks of a project, Prepare
// makes. On another, the devshell of the project's own flake must have been built for the flake.lock of trunk
// (PrepareFor), as a build may outlast a launch. The machine is asked for two files, and runs no nix. A
// devshell given as a flake reference only nix could tell of: the launch builds that one. In a container, on either
// machine, the project's volume must have been made, and Docker is asked for it.
func (b boundary) ReadyFor(ctx context.Context, c environment.Checkout, harness string) error {
	if b.container != nil {
		_, err := b.startsFrom(ctx, c.Repo, harness)
		return err
	}
	if b.p.Machine == nil {
		return nil
	}
	_, ready, err := b.prepared(ctx, environment.Run{Checkout: c, Harness: harness})
	if err == nil && !ready {
		err = b.notReady(c.Repo)
	}
	return err
}

// Prepared implements environment.Preparer, on another machine than this one, and in a container on either.
func (b boundary) Prepared(ctx context.Context, repo string) (name string, ready bool, err error) {
	if b.container != nil {
		name, _, ready, err = b.preparedContained(ctx, repo)
		return name, ready, err
	}
	if b.p.Machine == nil {
		return "", true, nil // a launch makes what it lacks
	}
	return b.prepared(ctx, environment.Run{Checkout: environment.Checkout{Repo: repo}})
}

func (b boundary) prepared(ctx context.Context, r environment.Run) (name string, ready bool, err error) {
	_, lock, own, err := b.p.ownFlake(ctx, b.run(r))
	if err != nil {
		return "", false, fmt.Errorf("%s: %w", r.Repo, err)
	}
	if !own {
		return "", true, nil
	}
	a, name := b.there(), b.p.ownShell(r.Repo, lock)
	err = a.within(ctx, machine.StepWait, func(ctx context.Context) error {
		_, err := b.p.built(ctx, name)
		return err
	})
	if errors.Is(err, errNotBuilt) {
		return name, false, nil
	}
	return name, err == nil, a.said(err)
}

// notReady is the devshell of repo's own flake not being built on b's machine, another than this one.
func (b boundary) notReady(repo string) error {
	return &environment.NotReadyError{Machine: b.on, Repo: repo, Lacks: fmt.Sprintf("no devshell built for the flake.lock of %s's trunk", repo)}
}

// PrepareFor implements environment.Preparer, on another machine than this one, where what it makes serves every
// playpen, and in a container on either.
func (b boundary) PrepareFor(ctx context.Context, repo string, say func(string)) error {
	if b.container != nil {
		return b.prepareContained(ctx, repo, say)
	}
	a := b.there()
	switch {
	case b.p.Machine == nil:
		return errors.New("a playpen on this machine needs no preparing")
	case b.p.Dir == "":
		return fmt.Errorf("machine.%s.workspace_root is not set: it names the directory there for the runs' checkouts", b.on)
	case b.p.Local == "":
		return errNoState
	}
	r := b.run(environment.Run{Checkout: environment.Checkout{Repo: repo}})
	rev, lock, own, err := b.p.ownFlake(ctx, r)
	if err != nil {
		return fmt.Errorf("%s: %w", repo, err)
	}
	if !own {
		return fmt.Errorf("the runs of %s get no devshell from its own flake: a launch builds theirs, and there is nothing to prepare", repo)
	}
	if err := a.within(ctx, machine.StepWait, func(ctx context.Context) (err error) {
		if b, err = b.known(ctx); err != nil || b.p.Nix != "" {
			return err
		}
		b.p.Nix, err = machine.LookPath(ctx, b.p.Machine, "nix", nil)
		return err
	}); err != nil {
		return a.said(err)
	}
	return a.said(b.p.prepareShell(ctx, r, rev, lock, b.on, say))
}

// Prepare implements environment.Environment. The launch holds its profile's Lock until it has
// started.
func (b boundary) Prepare(ctx context.Context, r environment.Run) (environment.Launch, error) {
	var none environment.Launch
	if b.p.Machine != nil {
		return b.prepareThere(ctx, r)
	}
	if err := b.p.ready(); err != nil {
		return none, fmt.Errorf("sandboxing the run: %w", err)
	}
	run, dir := b.run(r), r.Path
	if b.container != nil {
		if r.Review {
			return none, errReviewContained
		}
		var err error
		if run.Contained, err = b.startsFrom(ctx, r.Repo, r.Harness); err != nil {
			return none, err
		}
	}
	if r.Review {
		dir = run.Review
		if err := fill(ctx, b.p.machine(), dir, r.Files); err != nil {
			return none, err
		}
	} else if len(r.Files) > 0 {
		if err := writeInto(ctx, b.p.machine(), dir, r.Files); err != nil {
			return none, err
		}
	}
	unlock, err := b.p.Lock(ctx, run)
	if err != nil {
		return none, fmt.Errorf("sandboxing the run: %w", err)
	}
	argv, err := b.p.Prepare(ctx, run)
	if err != nil {
		unlock()
		return none, fmt.Errorf("sandboxing the run: %w", err)
	}
	return environment.Launch{Argv: argv, Dir: dir, Refused: refusedInside, Started: startedBy(unlock),
		HarnessVersion: b.containedVersion(ctx, run.Contained, run.Kind)}, nil
}

// startedBy is an environment.Launch.Started that lets go of the run by unlock, and has nothing to warn of.
func startedBy(unlock func()) func() []string {
	return sync.OnceValue(func() []string { unlock(); return nil })
}

// run is r as Playpen takes it.
func (b boundary) run(r environment.Run) Run {
	h := b.cfg.Harness[r.Harness]
	program, toolchain := b.cfg.Sandboxed(b.on, r.Harness)
	account := b.cfg.Account[h.AccountName()]
	host := b.p.Host.For(r.Repo)
	name := host.Identity.MinterName(account.GitHubMinter)
	account.GitHubMinter = host.Minter(account.GitHubMinter)
	run := Run{
		Repo: r.Repo, Project: b.cfg.Projects.Project(r.Repo).Path, Checkout: r.Path, Name: r.Name, ReadOnly: r.ReadOnly, Shared: r.Shared,
		Program: program, Args: r.Args, Account: account, GitHubMinter: name,
		Kind: h.Kind, Harness: r.Harness, AccountName: h.AccountName(), Toolchain: toolchain, NoNix: b.noNix(),
		Devshells: b.cfg.DevshellRefs(r.Repo), Library: b.cfg.SandboxDevshell,
	}
	if r.Review {
		run.Review = ReviewDir(b.p.Dir, r.Repo, r.Name)
	}
	if b.p.Machine != nil {
		run.Tokens = path.Join(RunDir(b.p.Dir, r.Repo, r.Name), tokensDir)
	}
	return run
}

// prepareThere is Prepare for a run on another machine, whose tokens are minted here (handOver) once all else is
// ready. The devshell of the project's own flake must be there (ReadyFor). One given as a flake reference is built, and
// when that takes longer than machine.TransferWait the launch fails with the command that builds it there by hand
// (slowShell); what was built is kept.
func (b boundary) prepareThere(ctx context.Context, r environment.Run) (_ environment.Launch, err error) {
	var none environment.Launch
	a := b.there()
	failed := func(err error) (environment.Launch, error) {
		return none, fmt.Errorf("sandboxing the run: %w", a.said(err))
	}
	if r.Review {
		return none, errReviewThere
	}
	if err := b.cfg.CanGoElsewhere(r.Harness, b.kind()); err != nil {
		return none, err
	}
	if _, err := a.place(r.Checkout); err != nil {
		return none, err
	}
	if b.p.Local == "" {
		return failed(errNoState)
	}
	if err := a.within(ctx, machine.StepWait, func(ctx context.Context) (err error) {
		b, err = b.located(ctx)
		return err
	}); err != nil {
		return failed(err)
	}
	if err := b.p.ready(); err != nil {
		return failed(err)
	}
	run := b.run(r)
	if b.container != nil {
		if run.Contained, err = b.startsFrom(ctx, r.Repo, r.Harness); err != nil {
			return none, err
		}
	}
	unlock, err := b.p.Lock(ctx, run) // waits for another launch, not for the machine
	if err != nil {
		return failed(err)
	}
	defer func() {
		if err != nil {
			unlock()
		}
	}()
	var argv []string
	late := false
	if err := a.within(ctx, machine.TransferWait, func(ctx context.Context) (err error) {
		if len(r.Files) > 0 {
			if err := writeInto(ctx, b.p.Machine, r.Path, r.Files); err != nil {
				return err
			}
		}
		argv, err = b.p.Prepare(ctx, run)
		late = ctx.Err() != nil
		return err
	}); err != nil {
		if errors.Is(err, errNotBuilt) { // since ReadyFor was asked
			return none, b.notReady(r.Repo)
		}
		if errors.Is(err, errNotLinked) { // which ReadyFor, running no nix, cannot tell
			err = fmt.Errorf("%w: run `%s`, which builds it again", err, vocab.Unprepared{Machine: b.on, Repo: r.Repo}.Command())
		}
		if sh := (*shellError)(nil); late && ctx.Err() == nil && errors.As(err, &sh) && sh.sh.ref != "" {
			err = b.slowShell(sh.sh)
		}
		return failed(err)
	}
	undo, err := b.handOver(ctx, r.Checkout, run)
	if err != nil {
		return none, errors.Join(err, undo(ctx))
	}
	return environment.Launch{Argv: argv, Dir: r.Path, Refused: refusedInside, Started: startedBy(unlock), Undo: undo,
		HarnessVersion: b.containedVersion(ctx, run.Contained, run.Kind)}, nil
}

// slowShell is devshell sh, a flake reference, not being there once machine.TransferWait has passed. It names the way to
// build one that needs longer, which no launch would ever finish. A machine that stopped answering meanwhile
// looks the same from here.
func (b boundary) slowShell(sh shell) error {
	return fmt.Errorf("the devshell was not built on machine %s within %s: run `nix develop %s -c true` there, which has no such limit, then dispatch again; if that is quick, the machine had stopped answering",
		b.on, machine.TransferWait, machine.Quote(sh.ref))
}

// errReviewContained is a reviewer asked for in a container.
var errReviewContained = errors.New("a reviewer runs in a playpen, never in a container")

// kind is the kind of environment b is.
func (b boundary) kind() string {
	if b.container != nil {
		return config.KindContainer
	}
	return config.KindPlaypen
}

// errReviewThere is a reviewer asked for on another machine.
var errReviewThere = errors.New("a reviewer works on this machine")

// Collect implements environment.Environment.
func (b boundary) Collect(c environment.Checkout) environment.Collected {
	if b.p.Machine != nil {
		return fetched{b.there(), c}
	}
	return collected{b: b, c: c}
}

// Rest implements environment.Environment: a playpen is no more than its agent's processes.
func (boundary) Rest(context.Context, environment.Checkout, environment.Reading) error { return nil }

// Remove implements environment.Environment: the trust of the run's agy profiles, then the run's
// directory.
func (b boundary) Remove(c environment.Checkout) (left []string) {
	if b.p.Machine != nil {
		return b.removeThere(c)
	}
	if b.p.Dir == "" {
		return nil
	}
	if b.container != nil {
		ctx, cancel := context.WithTimeout(context.Background(), machine.StepWait)
		defer cancel()
		if err := b.removeContainer(ctx, c); err != nil {
			left = append(left, err.Error()+"; remove it by hand")
		}
	}
	if b.p.Agents != "" {
		// All of it, where Untrust bounds only its wait for launches: this is all on this machine.
		ctx, cancel := context.WithTimeout(context.Background(), untrustWait)
		defer cancel()
		if err := b.p.Untrust(ctx, c.Repo, c.Name, c.Path); err != nil {
			left = append(left, stillTrusted(err))
		}
	}
	if err := Remove(b.p.Dir, c.Repo, c.Name); err != nil {
		left = append(left, fmt.Sprintf("not its sandbox's policy: %v; remove it by hand", err))
	}
	return left
}

func stillTrusted(err error) string {
	return fmt.Sprintf("still trusted by its agy profile: %v; remove it there by hand", err)
}

// removeThere is Remove for a run on another machine: its checkout goes too, with the directory beside the
// checkouts for what is on its way, as away's Remove has it. Nothing is touched unless c is where such a
// run's checkout is, and each path deleted must be in the directory configured for it.
//
// What is left keeps the run on its record, to be removed again by the next refresh. Trust that cannot be
// dropped is no reason for that for ever, as an agent can break its own settings: it is said by the call
// that deletes the checkout, and the next one tries it once more and lets it go.
func (b boundary) removeThere(c environment.Checkout) (left []string) {
	a := b.there()
	at, err := a.place(c)
	if err != nil {
		return []string{a.said(err).Error()}
	}
	var trusted error
	var there bool
	err = a.within(context.Background(), machine.StepWait, func(ctx context.Context) (err error) {
		if there, err = machine.Exists(ctx, a.m, at.checkout); err != nil {
			return err
		}
		if b.container != nil {
			if err := b.removeContainer(ctx, c); err != nil {
				return err
			}
		}
		b, err := b.known(ctx)
		if err != nil {
			return err
		}
		// First, as a folder is trusted by its real path, which cannot be told once it is gone.
		if b.p.Dir != "" {
			trusted = b.p.Untrust(ctx, c.Repo, c.Name, c.Path)
			if trusted != nil && (ctx.Err() != nil || errors.Is(trusted, machine.ErrNotReachable)) {
				err, trusted = trusted, nil // nothing is deleted, so the next call has all of it to do
				return err
			}
		}
		if err := removeIn(ctx, a.m, at.root, at.checkout, at.run); err != nil || b.p.Dir == "" {
			return err
		}
		return removeIn(ctx, a.m, path.Clean(b.p.Dir), RunDir(b.p.Dir, c.Repo, c.Name))
	})
	// Whatever err is: a machine that stopped answering since may have deleted the checkout.
	if trusted != nil && there {
		left = append(left, stillTrusted(a.said(trusted)))
	}
	if err != nil {
		left = append(left, a.said(err).Error())
	} else if err := b.forget(c); err != nil {
		left = append(left, fmt.Sprintf("not when its tokens expire: %v; remove it by hand", err))
	}
	return left
}

// refusal is playpen's refusal line, as an environment.ErrRefused.
type refusal string

func (r refusal) Error() string { return "playpen refused the run: " + string(r) }

// Is reports r an environment.ErrRefused.
func (r refusal) Is(target error) bool { return target == environment.ErrRefused }

// refused is playpen's refusal on screen as an error, nil when it shows none. The command line
// typed into the pane is never one: a refusal's line starts `playpen: refusal.`.
func refused(screen []byte) error {
	if line := Refusal(screen); line != "" {
		return refusal(line)
	}
	return nil
}

// fill makes dir on m, a reviewer's directory, anew, holding files, read-only, by their slash-separated
// paths in it.
func fill(ctx context.Context, m machine.Machine, dir string, files map[string][]byte) error {
	if err := machine.Remove(ctx, m, dir); err != nil {
		return err
	}
	if err := machine.MkdirAll(ctx, m, dir); err != nil {
		return err
	}
	made := map[string]bool{dir: true}
	for name, data := range files {
		rel := filepath.FromSlash(name)
		if !filepath.IsLocal(rel) {
			return fmt.Errorf("%s is not inside the reviewer's directory", name)
		}
		at := filepath.Join(dir, rel)
		if parent := filepath.Dir(at); !made[parent] {
			if err := machine.MkdirAll(ctx, m, parent); err != nil {
				return err
			}
			made[parent] = true
		}
		if err := m.WriteFile(ctx, at, data, 0o444); err != nil {
			return err
		}
	}
	return nil
}

// writeInto writes files into checkout ws on m, each directly under publish.ReportDir. The sandboxed
// agent before could have made that directory, or a file in it, a link out of the checkout: the
// directory must be one, and a file is made anew.
func writeInto(ctx context.Context, m machine.Machine, ws string, files map[string][]byte) error {
	if err := machine.MkdirIn(ctx, m, ws, 0o755, publish.ReportDir); err != nil {
		return err
	}
	dir := filepath.Join(ws, publish.ReportDir)
	for name, data := range files {
		path := filepath.Join(ws, filepath.FromSlash(name))
		if filepath.Dir(path) != dir {
			return fmt.Errorf("%s is not directly under %s", name, publish.ReportDir)
		}
		// It follows no link, and takes a directory left in the file's place too.
		if err := machine.Remove(ctx, m, path); err != nil {
			return err
		}
		if data == nil {
			continue
		}
		if err := m.WriteFile(ctx, path, data, 0o644); err != nil {
			return err
		}
	}
	return nil
}
