package sandbox

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sync"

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

// Environments are cfg's environments: playpen's for the projects that name none, and one for each
// [environment.<name>] of kind playpen or host. One of kind vm is not among them: package vm's are for
// the caller to add. at is where playpen's finds its programs, given its command. machines are the
// configured machines that are not this one, by name, and temp a directory for what is collected from them.
func Environments(cfg config.Config, host hosttools.Tools, at func(command string) Paths, machines map[string]machine.Machine, temp string) environment.Set {
	out := environment.Set{Default: New(cfg, host, at(cfg.Playpen.Command)), ByName: map[string]environment.Environment{},
		Name: func(repo, claimed string) string { return cfg.Place(repo, claimed).Name }, Reviews: cfg.ReviewEnvironment,
		Away: cfg.Elsewhere, Elsewhere: map[string]environment.Environment{}}
	for name, m := range machines {
		out.Elsewhere[name] = away{cfg: cfg, name: name, m: m, host: host, temp: temp}
	}
	for name, e := range cfg.Environment {
		switch e.Kind {
		case config.KindPlaypen:
			command := cfg.PlaypenCommand(name)
			out.ByName[name] = newBoundary(cfg, host, at(command), command)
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
}

// Allows implements environment.Environment. Playpen confines what an agent can read, write and
// authenticate as, never the network; the nix daemon is outside its reach (ADR 0025).
func (b boundary) Allows() environment.Allows {
	a := environment.Allows{Network: environment.NetworkOpen, SharedStore: true}
	if err := b.p.CheckShared(); err != nil {
		a.SharedStore, a.NoSharedStore = false, err.Error()
	}
	return a
}

// Preflight implements environment.Environment: Preflight's lines, and the state directories, without
// which there is nowhere for a run's policy, nor for a reviewer.
func (b boundary) Preflight(_ context.Context, harnesses ...string) []environment.Readiness {
	out := make([]environment.Readiness, len(harnesses))
	for i, harness := range harnesses {
		if !b.cfg.Boxable(harness) {
			continue
		}
		if b.p.Machine != nil {
			out[i].Failures = []string{fmt.Sprintf("harness %s: %v", harness, errElsewhere)}
			continue
		}
		failures, warnings := Preflight(b.cfg, b.command, b.p.Host.Env, harness)
		if b.p.Dir == "" || b.p.Agents == "" {
			failures = append(failures, fmt.Sprintf("harness %s: %v", harness, errNoState))
		}
		out[i] = environment.Readiness{Failures: failures, Warnings: warnings}
	}
	return out
}

// errNoState is a playpen with nowhere to keep a run's policy.
var errNoState = errors.New("no state directory for the sandbox's policy: set HOME or XDG_STATE_HOME")

// ReadyFor implements environment.Environment: what a playpen lacks of a project, Prepare makes.
func (boundary) ReadyFor(context.Context, environment.Checkout, string) error { return nil }

// errElsewhere refuses what is only done on the main machine, for a run on another (Playpen.Machine).
var errElsewhere = errors.New("not supported for a run on another machine yet")

// Prepare implements environment.Environment. The launch holds its profile's Lock until it has
// started.
func (b boundary) Prepare(ctx context.Context, r environment.Run) (environment.Launch, error) {
	var none environment.Launch
	if err := b.p.ready(); err != nil {
		return none, fmt.Errorf("sandboxing the run: %w", err)
	}
	h := b.cfg.Harness[r.Harness]
	run := Run{
		Repo: r.Repo, Project: b.cfg.Projects.Project(r.Repo).Path, Checkout: r.Path, Name: r.Name, ReadOnly: r.ReadOnly, Shared: r.Shared,
		Program: h.SandboxProgram(), Args: r.Args, Account: b.cfg.Account[h.AccountName()],
		Kind: h.Kind, Harness: r.Harness, AccountName: h.AccountName(), Toolchain: h.SandboxToolchain,
		Devshells: b.cfg.DevshellRefs(r.Repo), Library: b.cfg.SandboxDevshell,
	}
	dir := r.Path
	if r.Review {
		dir = ReviewDir(b.p.Dir, r.Repo, r.Name)
		run.Review = dir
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
	return environment.Launch{Argv: argv, Dir: dir, Refused: refused, Started: sync.OnceFunc(unlock)}, nil
}

// Collect implements environment.Environment.
func (b boundary) Collect(c environment.Checkout) environment.Collected {
	if b.p.Machine != nil {
		return elsewhere{}
	}
	return collected{b: b, c: c}
}

// Rest implements environment.Environment: a playpen is no more than its agent's processes.
func (boundary) Rest(context.Context, environment.Checkout, environment.Reading) error { return nil }

// Remove implements environment.Environment: the trust of the run's agy profiles, then the run's
// directory. Both are left on another machine, never looked for at their paths on this one.
func (b boundary) Remove(c environment.Checkout) (left []string) {
	if b.p.Dir == "" {
		return nil
	}
	if b.p.Machine != nil {
		return []string{fmt.Sprintf("not its sandbox's policy, nor its agy profile's trust: %v; remove them there by hand", errElsewhere)}
	}
	if b.p.Agents != "" {
		if err := b.p.Untrust(c.Repo, c.Name, c.Path); err != nil {
			left = append(left, fmt.Sprintf("still trusted by its agy profile: %v; remove it there by hand", err))
		}
	}
	if err := Remove(b.p.Dir, c.Repo, c.Name); err != nil {
		left = append(left, fmt.Sprintf("not its sandbox's policy: %v; remove it by hand", err))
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
