package dispatch

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/firefly-engineering/quartermaster/internal/command"
	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/environment"
	"github.com/firefly-engineering/quartermaster/worklog/internal/hosttools"
	"github.com/firefly-engineering/quartermaster/worklog/internal/machine"
	"github.com/firefly-engineering/quartermaster/worklog/internal/sandbox"
)

// probeWait bounds looking at what another machine that answers has.
const probeWait = 30 * time.Second

// MachinePreflight is what a configured machine lacks of what the configuration says it has.
type MachinePreflight struct {
	// Silent is why its rex server does not answer, nil when it does: nothing else was then looked at.
	Silent error
	// Broken is why no run can go there: its directory for checkouts, or that it could not be looked at.
	Broken error
	// Missing is each capability it declares that is not there, a harness's name among them, to why.
	Missing map[string]string
}

// Failures is what fails, one line each.
func (p MachinePreflight) Failures() []string {
	var out []string
	for _, err := range []error{p.Silent, p.Broken} {
		if err != nil {
			out = append(out, err.Error())
		}
	}
	for _, name := range slices.Sorted(maps.Keys(p.Missing)) {
		out = append(out, name+": "+p.Missing[name])
	}
	return out
}

// need is a program that a capability of a machine rests on.
type need struct {
	capability string
	programs   []string // any of them will do
}

// needsOf is the programs of what the machine called name declares: a harness's, nix, and that of each
// isolation. What says only what the machine is, as its system, has none.
func needsOf(cfg config.Config, name string) []need {
	var out []need
	for _, c := range cfg.Machine[name].Capabilities {
		h, harness := cfg.Harness[c]
		switch {
		case harness && cfg.Elsewhere(name):
			out = append(out, need{c, []string{h.Program()}})
		case harness:
			out = append(out, need{c, []string{h.Program(), h.SandboxProgram()}}) // by how a run is isolated here
		case c == environment.NeedNix:
			out = append(out, need{c, []string{"nix"}})
		case c == environment.KindPlaypen:
			out = append(out, need{c, []string{cfg.PlaypenCommand("")}})
		case c == environment.KindVM:
			out = append(out, need{c, []string{"tart"}})
		}
	}
	return out
}

// PreflightMachine checks the configured machine called name, which is m, nil for this one, whose programs
// are looked for with host's environment: that its rex server answers, that what it declares is there, and
// the directory for its checkouts. A harness that another machine declares must be one that can be started
// there too, with the minters of its account here. It starts no agent and changes nothing.
func PreflightMachine(ctx context.Context, cfg config.Config, envs environment.Environments, host hosttools.Tools, name string, m machine.Machine) MachinePreflight {
	out := MachinePreflight{Missing: map[string]string{}}
	if !cfg.Elsewhere(name) {
		for _, n := range needsOf(cfg, name) {
			why := ""
			for _, program := range n.programs {
				if why = sandbox.Absent(program, host.Env); why == "" {
					break
				}
			}
			if why != "" {
				out.Missing[n.capability] = why
			}
		}
		return out
	}
	if m == nil {
		out.Silent = errors.New("it cannot be reached from here")
		return out
	}
	asking, cancel := context.WithTimeout(ctx, machine.AnswerWait)
	defer cancel()
	if _, err := m.Rex().WorkspaceList(asking); err != nil {
		out.Silent = fmt.Errorf("its rex server does not answer: %w", err)
		return out
	}
	if err := machine.Within(ctx, name, probeWait, func(ctx context.Context) error { return out.look(ctx, cfg, name, m) }); err != nil {
		out.Broken = err
		if errors.Is(err, machine.ErrNotReachable) {
			out.Broken, out.Silent = nil, err
		}
		return out
	}
	harnesses := slices.DeleteFunc(slices.Clone(cfg.Candidate(name).Harnesses), func(h string) bool {
		return out.Missing[h] != "" || !slices.Contains(cfg.Machine[name].Capabilities, h)
	})
	out.start(ctx, envs, environment.Placed{Machine: name}, harnesses)
	return out
}

// start adds to p those of harnesses that cannot be started in the environment of a run placed as at.
func (p *MachinePreflight) start(ctx context.Context, envs environment.Environments, at environment.Placed, harnesses []string) {
	if envs == nil || len(harnesses) == 0 {
		return
	}
	env, err := envs.For(at)
	if err != nil {
		p.Broken = err
		return
	}
	for i, r := range env.Preflight(ctx, harnesses...) {
		if len(r.Failures) > 0 {
			p.Missing[harnesses[i]] = strings.Join(r.Failures, "; ")
		}
	}
}

// look sets what m, the other machine called name, lacks: the directory for its checkouts, and the programs
// of what it declares. The error is of a machine that could not be looked at.
func (p *MachinePreflight) look(ctx context.Context, cfg config.Config, name string, m machine.Machine) error {
	root := cfg.Machine[name].WorkspaceRoot
	paths := []string{root}
	if root == "" {
		p.Broken, paths = noRoot(name), nil
	}
	needs := needsOf(cfg, name)
	for _, n := range needs {
		if filepath.IsAbs(n.programs[0]) {
			paths = append(paths, n.programs[0])
		}
	}
	found, err := machine.Look(ctx, m, paths...)
	if err != nil {
		return err
	}
	at := map[string]machine.Found{}
	for i, path := range paths {
		at[path] = found[i]
	}
	if root != "" && !at[root].Dir {
		p.Broken = fmt.Errorf("its workspace_root %s is not a directory there", root)
	}
	why, errs := make([]string, len(needs)), make([]error, len(needs))
	var wg sync.WaitGroup
	for i, n := range needs {
		program := n.programs[0]
		if filepath.IsAbs(program) {
			if !at[program].File {
				why[i] = program + " is not a file there"
			}
			continue
		}
		wg.Go(func() {
			switch _, err := machine.LookPath(ctx, m, program, nil); {
			case errors.Is(err, command.NotFound(program)):
				why[i] = program + " not found on PATH there"
			default:
				errs[i] = err
			}
		})
	}
	wg.Wait()
	for i, n := range needs {
		if why[i] != "" {
			p.Missing[n.capability] = why[i]
		}
	}
	return errors.Join(errs...)
}
