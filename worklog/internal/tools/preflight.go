package tools

import (
	"context"
	"maps"
	"slices"
	"sync"

	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/dispatch"
	"github.com/firefly-engineering/quartermaster/worklog/internal/environment"
	"github.com/firefly-engineering/quartermaster/worklog/internal/hosttools"
	"github.com/firefly-engineering/quartermaster/worklog/internal/machine"
)

// PreflightInput is preflight's input: it takes none.
type PreflightInput struct{}

// PreflightOutput is preflight's result.
type PreflightOutput struct {
	Harnesses  []HarnessPreflight  `json:"harnesses" jsonschema:"every configured harness, by name, for the projects with no environment, named or by default; then, with a vm or container environment configured, each harness only a reviewer would be on in the default playpen, marked review_only; then, as environment +sandbox, each harness playpen can run, when a project's isolation alone puts its runs in the default playpen; then, for each playpen, vm or container environment by name (a container's not when this machine, by its table, offers none), each harness it can run"`
	Machines   []MachinePreflight  `json:"machines,omitempty" jsonschema:"every configured machine, by name (ADR 0033); absent when none is"`
	Identities []IdentityPreflight `json:"identities,omitempty" jsonschema:"each GitHub identity that a project names and whose own github_minter does not resolve, by name: the sandboxed runs of its projects alone are refused"`
}

// IdentityPreflight is what a GitHub identity lacks (dispatch.PreflightIdentity).
type IdentityPreflight struct {
	Identity string   `json:"identity"`
	Failures []string `json:"failures"`
}

// MachinePreflight is what one configured machine lacks of what its table declares (dispatch.PreflightMachine).
type MachinePreflight struct {
	Machine    string   `json:"machine"`
	Unanswered bool     `json:"unanswered,omitempty" jsonschema:"its rex server does not answer, which is its one failure: nothing else was looked at"`
	Failures   []string `json:"failures,omitempty" jsonschema:"one line each: its rex server, its workspace_root, or a capability it declares, by name, and why it is not there; absent when nothing is missing"`
	Warnings   []string `json:"warnings,omitempty" jsonschema:"one line each, of another machine than this one, naming the harness and what may get its launch there refused; nothing is held back for it"`
}

// HarnessPreflight is what one harness's sandboxed launch lacks, and what may stop it.
type HarnessPreflight struct {
	Harness     string   `json:"harness"`
	Environment string   `json:"environment,omitempty" jsonschema:"the configured environment the launch is in, or +sandbox for the default playpen by a project's isolation; absent for that of the harness's own sandbox key, and in a review_only entry"`
	ReviewOnly  bool     `json:"review_only,omitempty" jsonschema:"the entry is about a reviewer in the default playpen alone, for the runs of a vm or container environment: no dispatch on the harness depends on it"`
	Failures    []string `json:"failures,omitempty" jsonschema:"one line each, naming the harness and what is missing; absent when nothing is, or the harness is not sandboxed"`
	Warnings    []string `json:"warnings,omitempty" jsonschema:"one line each, naming what may get the launch refused; nothing is held back for it"`
}

// preflight checks, with their environment, that each sandboxed harness can be launched.
func (d Deps) preflight(ctx context.Context, _ PreflightInput) (PreflightOutput, error) {
	return PreflightOutput{Harnesses: Preflights(ctx, d.Config, d.Environment), Machines: PreflightMachines(ctx, d.Config, d.Environment, d.Host, d.Machines),
		Identities: PreflightIdentities(d.Config, d.Host.Env)}, nil
}

// PreflightIdentities is the identities that a project of cfg names and that lack something. It is no harness's
// failure, which would hold the work of every project on it.
func PreflightIdentities(cfg config.Config, env []string) (out []IdentityPreflight) {
	named := map[string]bool{}
	for _, key := range cfg.Projects.Keys() {
		named[cfg.IdentityOf(key).Name] = true
	}
	for _, name := range slices.Sorted(maps.Keys(named)) {
		if why := dispatch.PreflightIdentity(cfg.Identity[name], env); why != "" {
			out = append(out, IdentityPreflight{Identity: name, Failures: []string{why}})
		}
	}
	return out
}

// PreflightMachines is the preflight of every machine of cfg, asked all at once. The others than this one are
// reached through machines.
func PreflightMachines(ctx context.Context, cfg config.Config, envs environment.Environments, host hosttools.Tools, machines map[string]machine.Machine) []MachinePreflight {
	names := slices.Sorted(maps.Keys(cfg.Machine))
	if len(names) == 0 {
		return nil
	}
	out := make([]MachinePreflight, len(names))
	var wg sync.WaitGroup
	for i, name := range names {
		wg.Go(func() {
			p := dispatch.PreflightMachine(ctx, cfg, envs, host, name, machines[name])
			out[i] = MachinePreflight{Machine: name, Unanswered: p.Silent != nil, Failures: p.Failures(), Warnings: p.Warnings}
		})
	}
	wg.Wait()
	return out
}

// Preflights is the preflight of every harness of cfg in each of envs that a run may start it in,
// and, when a vm or a container is configured, in the default playpen, which reviews its runs, for those whose own
// sandbox key does not already ask for it.
func Preflights(ctx context.Context, cfg config.Config, envs environment.Environments) []HarnessPreflight {
	out := []HarnessPreflight{}
	in := func(name string, review bool, runs func(harness string) bool) {
		harnesses := slices.DeleteFunc(slices.Sorted(maps.Keys(cfg.Harness)), func(h string) bool { return !runs(h) })
		var ready []environment.Readiness
		at := name
		if name == environment.BySandbox {
			at = "" // the default playpen, whatever the harness's sandbox key says
		}
		env, err := envs.Named(at)
		if err == nil {
			ready = env.Preflight(ctx, harnesses...)
			if vc, ok := env.(environment.VersionChecker); ok {
				var okIdx []int
				var okHarnesses []string
				for i, h := range harnesses {
					if (name != "" || review || cfg.Harness[h].Sandbox != "") && len(ready[i].Failures) == 0 {
						okIdx = append(okIdx, i)
						okHarnesses = append(okHarnesses, h)
					}
				}
				if len(okHarnesses) > 0 {
					for j, ws := range vc.CheckVersions(ctx, okHarnesses...) {
						ready[okIdx[j]].Warnings = append(ready[okIdx[j]].Warnings, ws...)
					}
				}
			}
		}
		for i, h := range harnesses {
			p := HarnessPreflight{Harness: h, Environment: name, ReviewOnly: review}
			if err != nil {
				p.Failures = []string{err.Error()}
			} else if name != "" || review || cfg.Harness[h].Sandbox != "" { // with no environment named, only that key puts a run in one
				p.Failures, p.Warnings = ready[i].Failures, ready[i].Warnings
			}
			out = append(out, p)
		}
	}
	in("", false, func(string) bool { return true })
	for _, e := range cfg.Environment {
		if e.Kind == config.KindVM || e.Kind == config.KindContainer {
			in("", true, func(h string) bool { return cfg.Harness[h].Sandbox == "" && cfg.Boxable(h) })
			break
		}
	}
	if slices.ContainsFunc(cfg.Projects.Keys(), func(key string) bool {
		return dispatch.RunEnvironment(cfg, envs, key) == environment.BySandbox
	}) {
		in(environment.BySandbox, false, cfg.Boxable)
	}
	for _, name := range slices.Sorted(maps.Keys(cfg.Environment)) {
		kind := cfg.Environment[name].Kind
		if main := cfg.MainMachine(); kind == config.KindContainer && main != "" && !cfg.Declares(main, kind) {
			continue // for other machines, whose own preflight says it
		}
		if kind != config.KindHost {
			in(name, false, func(h string) bool { return cfg.BoxableIn(kind, h) })
		}
	}
	return out
}
