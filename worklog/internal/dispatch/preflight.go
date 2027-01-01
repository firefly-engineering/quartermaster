package dispatch

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/firefly-engineering/quartermaster/internal/identity"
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
	// Warnings are what may get a launch there refused, one line each: nothing is held back for them.
	Warnings []string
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
// isolation. What says only what the machine is, as its system, has none. kinds is how the runs on another machine
// than this one are isolated: a harness is looked for as each of them starts it. playpens is the environments
// that those in a playpen are in, "" the default one, whose executables the capability rests on.
func needsOf(cfg config.Config, name string, kinds, playpens []string) []need {
	var out []need
	for _, c := range cfg.Machine[name].Capabilities {
		h, harness := cfg.Harness[c]
		switch {
		case harness && cfg.Elsewhere(name):
			for _, kind := range kinds {
				program := h.Program()
				if kind == environment.KindContainer {
					continue // it is inside, and its environment says when it is not (ReadyFor)
				}
				if kind != environment.KindHost {
					program, _ = cfg.Sandboxed(name, c)
				}
				out = append(out, need{c, []string{program}})
			}
		case harness:
			out = append(out, need{c, []string{h.Program(), h.SandboxProgram()}}) // by how a run is isolated here
		case c == environment.NeedNix:
			out = append(out, need{c, []string{"nix"}})
		case c == environment.KindPlaypen:
			for _, env := range playpens {
				out = append(out, need{c, []string{cfg.PlaypenOn(name, env)}})
			}
		case c == environment.KindContainer:
			out = append(out, need{c, []string{"docker"}})
			for _, env := range playpens {
				out = append(out, need{c, []string{cfg.PlaypenOn(name, env)}})
			}
		case c == environment.KindVM:
			out = append(out, need{c, []string{"tart"}})
		}
	}
	return out
}

// PreflightIdentity is why the github_minter of who's own does not resolve with env, "" when it does, or who has none.
func PreflightIdentity(who identity.Identity, env []string) string {
	if len(who.GitHubMinter) == 0 {
		return ""
	}
	if why := sandbox.Absent(who.GitHubMinter[0], env); why != "" {
		return "identity " + who.Name + ": github_minter " + why
	}
	return ""
}

// PreflightMachine checks the configured machine called name, which is m, nil for this one, whose programs
// are looked for with host's environment: that its rex server answers, that what it declares is there, and
// the directory for its checkouts. A harness that another machine declares must be one that can be started
// there too, with the minters of its account here, in each isolation the machine declares that it can start in. It starts no agent, and changes nothing but to keep
// what a nix store said a program needs.
func PreflightMachine(ctx context.Context, cfg config.Config, envs environment.Environments, host hosttools.Tools, name string, m machine.Machine) MachinePreflight {
	if cfg.Elsewhere(name) {
		return preflightAway(ctx, cfg, envs, host, name, m, "", nil, true)
	}
	out := MachinePreflight{Missing: map[string]string{}}
	for _, n := range needsOf(cfg, name, nil, []string{""}) {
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

// preflightAway is PreflightMachine of another machine than this one, for the runs of repo claimed in each of
// claims: nil is one in each isolation it declares, or on its bare host when it declares none. When checkVersions
// is true, each declared harness whose kind has a version command is also compared with this machine's.
func preflightAway(ctx context.Context, cfg config.Config, envs environment.Environments, host hosttools.Tools, name string, m machine.Machine, repo string, claims []string, checkVersions bool) MachinePreflight {
	out := MachinePreflight{Missing: map[string]string{}}
	if m == nil {
		out.Silent = errors.New("it cannot be reached from here")
		return out
	}
	declared := cfg.Machine[name].Capabilities
	if claims == nil {
		if slices.Contains(declared, environment.KindPlaypen) {
			claims = append(claims, environment.BySandbox)
		}
		contained := slices.Contains(declared, environment.KindContainer)
		for _, env := range slices.Sorted(maps.Keys(cfg.Environment)) {
			if contained && cfg.Environment[env].Kind == environment.KindContainer {
				claims = append(claims, env)
			}
		}
		if claims == nil && !contained || slices.Contains(declared, environment.KindHost) {
			claims = append(claims, environment.None)
		}
	}
	var playpens []string
	kinds := make([]string, len(claims))
	for i, claimed := range claims {
		kinds[i] = environment.KindHost
		if place := cfg.Place(repo, claimed); place.Boxed("") {
			kinds[i] = cmp.Or(place.Kind(""), environment.KindPlaypen) // of one no longer configured, For says so
			playpens = append(playpens, place.Name)
		}
	}
	if playpens == nil {
		playpens = []string{""}
	}
	asking, cancel := context.WithTimeout(ctx, machine.AnswerWait)
	defer cancel()
	if _, err := m.Rex().WorkspaceList(asking); err != nil {
		out.Silent = fmt.Errorf("its rex server does not answer: %w", err)
		return out
	}
	if err := machine.Within(ctx, name, probeWait, func(ctx context.Context) error { return out.look(ctx, cfg, name, m, kinds, playpens) }); err != nil {
		out.Broken = err
		if errors.Is(err, machine.ErrNotReachable) {
			out.Broken, out.Silent = nil, err
		}
		return out
	}
	for i, claimed := range claims {
		harnesses := slices.DeleteFunc(slices.Clone(cfg.Candidate(name).HarnessesIn(kinds[i])), func(h string) bool {
			return out.Missing[h] != "" || !slices.Contains(declared, h)
		})
		at := environment.Placed{Checkout: environment.Checkout{Repo: repo}, Claimed: claimed, Machine: name}
		if !out.grounded(ctx, envs, at, kinds[i]) {
			continue // for any harness
		}
		out.start(ctx, envs, at, harnesses, checkVersions)
	}
	if checkVersions {
		out.checkVersions(ctx, cfg, host, name, m, kinds)
	}
	return out
}

// checkVersions asks m, the other machine called name, for the version of each harness it declares (and is not
// missing) in its non-container isolations, compares it with this machine's, and adds a warning to p when older
// or unreadable. Container images are checked by their own environment's CheckVersions in start.
func (p *MachinePreflight) checkVersions(ctx context.Context, cfg config.Config, host hosttools.Tools, name string, m machine.Machine, kinds []string) {
	type probe struct {
		harness   string
		where     string
		kind      string
		thereProg string
		hereProgs []string
		args      []string
	}
	var probes []probe
	declared := slices.Clone(cfg.Machine[name].Capabilities)
	slices.Sort(declared)
	for _, c := range slices.Compact(declared) {
		h, ok := cfg.Harness[c]
		if !ok || p.Missing[c] != "" {
			continue
		}
		args, ok := environment.VersionArgs(h.Kind)
		if !ok {
			continue
		}
		var forHarness []probe
		seen := map[string]bool{}
		for _, kind := range kinds {
			if kind == environment.KindContainer {
				continue
			}
			thereProg := h.Program()
			hereProgs := []string{h.Program(), h.SandboxProgram()}
			if kind != environment.KindHost {
				thereProg, _ = cfg.Sandboxed(name, c)
				hereProgs = []string{h.SandboxProgram(), h.Program()}
			}
			if seen[thereProg] {
				continue
			}
			seen[thereProg] = true
			forHarness = append(forHarness, probe{harness: c, kind: h.Kind, thereProg: thereProg, hereProgs: hereProgs, args: args})
		}
		if len(forHarness) > 1 {
			for i := range forHarness {
				forHarness[i].where = "program " + forHarness[i].thereProg
			}
		}
		probes = append(probes, forHarness...)
	}
	if len(probes) == 0 {
		return
	}
	type answer struct {
		out []byte
		err error
	}
	there := make([]answer, len(probes))
	var wg sync.WaitGroup
	for i, pr := range probes {
		wg.Go(func() {
			there[i].out, there[i].err = environment.ReadVersionOutput(ctx, m, pr.thereProg, pr.args)
		})
	}
	wg.Wait()

	type localResult struct {
		out   []byte
		found bool
		err   error
	}
	localCache := map[string]localResult{}
	for i, pr := range probes {
		key := pr.kind + "\x00" + strings.Join(pr.hereProgs, "\x00")
		w := environment.CompareVersionWarning(pr.harness, pr.where, pr.kind, there[i].out, there[i].err, func() ([]byte, bool, error) {
			if res, ok := localCache[key]; ok {
				return res.out, res.found, res.err
			}
			out, found, err := environment.ReadLocalVersion(ctx, host, pr.hereProgs, pr.args)
			localCache[key] = localResult{out, found, err}
			return out, found, err
		})
		if w != "" && !slices.Contains(p.Warnings, w) {
			p.Warnings = append(p.Warnings, w)
		}
	}
}

// grounded reports whether the machine has what the environment of a run placed as at, of kind, rests on
// (environment.Grounded), and adds why not to p. One that cannot be asked is left to start.
func (p *MachinePreflight) grounded(ctx context.Context, envs environment.Environments, at environment.Placed, kind string) bool {
	if p.Missing[kind] != "" {
		return false
	}
	if envs == nil {
		return true
	}
	env, err := envs.For(at)
	g, ok := env.(environment.Grounded)
	if err != nil || !ok {
		return true
	}
	lacks, err := g.Ground(ctx)
	if err != nil {
		lacks = []string{err.Error()}
	}
	if len(lacks) > 0 {
		p.Missing[kind] = strings.Join(lacks, "; ")
	}
	return len(lacks) == 0
}

// start adds to p those of harnesses that cannot be started in the environment of a run placed as at, and what it warns of.
// When checkVersions is true, an environment implementing environment.VersionChecker also compares harness versions.
func (p *MachinePreflight) start(ctx context.Context, envs environment.Environments, at environment.Placed, harnesses []string, checkVersions bool) {
	if envs == nil || len(harnesses) == 0 {
		return
	}
	env, err := envs.For(at)
	if err != nil {
		p.Broken = err
		return
	}
	var okHarnesses []string
	for i, r := range env.Preflight(ctx, harnesses...) {
		for _, line := range r.Warnings {
			if !slices.Contains(p.Warnings, line) { // of another isolation
				p.Warnings = append(p.Warnings, line)
			}
		}
		if len(r.Failures) > 0 {
			p.Missing[harnesses[i]] = strings.Join(r.Failures, "; ")
		} else {
			okHarnesses = append(okHarnesses, harnesses[i])
		}
	}
	if checkVersions && len(okHarnesses) > 0 {
		if vc, ok := env.(environment.VersionChecker); ok {
			for _, ws := range vc.CheckVersions(ctx, okHarnesses...) {
				for _, line := range ws {
					if !slices.Contains(p.Warnings, line) {
						p.Warnings = append(p.Warnings, line)
					}
				}
			}
		}
	}
}

// look sets what m, the other machine called name, lacks: the directory for its checkouts, and the programs
// of what it declares, for runs isolated as each of kinds, in each of playpens (needsOf). The error is of a machine that could not be looked at.
func (p *MachinePreflight) look(ctx context.Context, cfg config.Config, name string, m machine.Machine, kinds, playpens []string) error {
	root := cfg.Machine[name].WorkspaceRoot
	paths := []string{root}
	if root == "" {
		p.Broken, paths = noRoot(name), nil
	}
	found, err := machine.Look(ctx, m, paths...)
	if err != nil {
		return err
	}
	if root != "" && !found[0].Dir {
		p.Broken = fmt.Errorf("its workspace_root %s is not a directory there", root)
	}
	needs := needsOf(cfg, name, kinds, playpens)
	var programs []string
	for _, n := range needs {
		programs = append(programs, n.programs[0])
	}
	_, missing, err := machine.Locate(ctx, m, programs...)
	if err != nil {
		return err
	}
	for _, n := range needs {
		if why := missing[n.programs[0]]; why != "" {
			p.Missing[n.capability] = why
		}
	}
	return nil
}
