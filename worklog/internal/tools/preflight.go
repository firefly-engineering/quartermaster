package tools

import (
	"context"
	"maps"
	"slices"

	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/dispatch"
	"github.com/firefly-engineering/quartermaster/worklog/internal/environment"
)

// PreflightInput is preflight's input: it takes none.
type PreflightInput struct{}

// PreflightOutput is preflight's result.
type PreflightOutput struct {
	Harnesses []HarnessPreflight `json:"harnesses" jsonschema:"every configured harness, by name, for the projects that name no environment; then, for each playpen environment by name, each harness it can run"`
}

// HarnessPreflight is what one harness's sandboxed launch lacks, and what may stop it.
type HarnessPreflight struct {
	Harness     string   `json:"harness"`
	Environment string   `json:"environment,omitempty" jsonschema:"the configured environment the launch is in; absent for that of the harness's own sandbox key"`
	Failures    []string `json:"failures,omitempty" jsonschema:"one line each, naming the harness and what is missing; absent when nothing is, or the harness is not sandboxed"`
	Warnings    []string `json:"warnings,omitempty" jsonschema:"one line each, naming what may get the launch refused; nothing is held back for it"`
}

// preflight checks, with their environment, that each sandboxed harness can be launched.
func (d Deps) preflight(context.Context, PreflightInput) (PreflightOutput, error) {
	return PreflightOutput{Harnesses: Preflights(d.Config, d.Environment)}, nil
}

// CheckEnvironments is what a dispatch would refuse of cfg's environments, for `worklog config check`
// (dispatch.CheckEnvironments).
func CheckEnvironments(cfg config.Config, envs environment.Environments) []error {
	return dispatch.CheckEnvironments(cfg, envs)
}

// Preflights is the preflight of every harness of cfg in each of envs that a run may start it in.
func Preflights(cfg config.Config, envs environment.Environments) []HarnessPreflight {
	out := []HarnessPreflight{}
	in := func(name string, runs func(harness string) bool) {
		env, err := envs.Named(name)
		for _, h := range slices.Sorted(maps.Keys(cfg.Harness)) {
			if runs(h) {
				p := HarnessPreflight{Harness: h, Environment: name}
				if err != nil {
					p.Failures = []string{err.Error()}
				} else {
					p.Failures, p.Warnings = env.Preflight(h)
				}
				out = append(out, p)
			}
		}
	}
	in("", func(string) bool { return true })
	for _, name := range slices.Sorted(maps.Keys(cfg.Environment)) {
		if cfg.Environment[name].Kind == config.KindPlaypen {
			in(name, cfg.Boxable)
		}
	}
	return out
}
