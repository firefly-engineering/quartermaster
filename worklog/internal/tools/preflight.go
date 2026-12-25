package tools

import (
	"context"
	"maps"
	"slices"

	"github.com/firefly-engineering/quartermaster/worklog/internal/sandbox"
)

// PreflightInput is preflight's input: it takes none.
type PreflightInput struct{}

// PreflightOutput is preflight's result.
type PreflightOutput struct {
	Harnesses []HarnessPreflight `json:"harnesses" jsonschema:"every configured harness, by name"`
}

// HarnessPreflight is what one harness's sandboxed launch lacks, and what may stop it.
type HarnessPreflight struct {
	Harness  string   `json:"harness"`
	Failures []string `json:"failures,omitempty" jsonschema:"one line each, naming the harness and what is missing; absent when nothing is, or the harness is not sandboxed"`
	Warnings []string `json:"warnings,omitempty" jsonschema:"one line each, naming what may get the launch refused; nothing is held back for it"`
}

// preflight checks, on this process's PATH, that each sandboxed harness can be launched.
func (d Deps) preflight(context.Context, PreflightInput) (PreflightOutput, error) {
	out := PreflightOutput{Harnesses: []HarnessPreflight{}}
	for _, name := range slices.Sorted(maps.Keys(d.Config.Harness)) {
		failures, warnings := sandbox.Preflight(d.Config, d.Host.Env, name)
		out.Harnesses = append(out.Harnesses, HarnessPreflight{Harness: name, Failures: failures, Warnings: warnings})
	}
	return out, nil
}
