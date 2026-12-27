package tools

import (
	"context"
	"maps"
	"slices"

	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/environment"
)

// PreflightInput is preflight's input: it takes none.
type PreflightInput struct{}

// PreflightOutput is preflight's result.
type PreflightOutput struct {
	Harnesses []HarnessPreflight `json:"harnesses" jsonschema:"every configured harness, by name, for the projects that name no environment; then, for each playpen environment or vm environment by name, each harness it can run"`
}

// HarnessPreflight is what one harness's sandboxed launch lacks, and what may stop it.
type HarnessPreflight struct {
	Harness     string   `json:"harness"`
	Environment string   `json:"environment,omitempty" jsonschema:"the configured environment the launch is in; absent for that of the harness's own sandbox key"`
	Failures    []string `json:"failures,omitempty" jsonschema:"one line each, naming the harness and what is missing; absent when nothing is, or the harness is not sandboxed"`
	Warnings    []string `json:"warnings,omitempty" jsonschema:"one line each, naming what may get the launch refused; nothing is held back for it"`
}

// preflight checks, with their environment, that each sandboxed harness can be launched.
func (d Deps) preflight(ctx context.Context, _ PreflightInput) (PreflightOutput, error) {
	return PreflightOutput{Harnesses: Preflights(ctx, d.Config, d.Environment)}, nil
}

// Preflights is the preflight of every harness of cfg in each of envs that a run may start it in.
func Preflights(ctx context.Context, cfg config.Config, envs environment.Environments) []HarnessPreflight {
	out := []HarnessPreflight{}
	in := func(name string, runs func(harness string) bool) {
		env, err := envs.Named(name)
		var asked *HarnessPreflight // the answer that does for every harness, once there is one
		for _, h := range slices.Sorted(maps.Keys(cfg.Harness)) {
			if !runs(h) {
				continue
			}
			p := HarnessPreflight{Harness: h, Environment: name}
			switch {
			case err != nil:
				p.Failures = []string{err.Error()}
			case name == "" && cfg.Harness[h].Sandbox == "": // with no environment named, only that key puts a run in one
			case asked != nil:
				p.Failures, p.Warnings = asked.Failures, asked.Warnings
			default:
				p.Failures, p.Warnings = env.Preflight(ctx, h)
				if env.SamePreflight() {
					asked = &p
				}
			}
			out = append(out, p)
		}
	}
	in("", func(string) bool { return true })
	for _, name := range slices.Sorted(maps.Keys(cfg.Environment)) {
		if cfg.Environment[name].Kind != config.KindHost {
			in(name, cfg.Boxable)
		}
	}
	return out
}
