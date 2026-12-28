package tools

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"github.com/firefly-engineering/quartermaster/internal/rex"
	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/environment"
	"github.com/firefly-engineering/quartermaster/worklog/internal/environment/environmenttest"
	"github.com/firefly-engineering/quartermaster/worklog/internal/hosttools"
	"github.com/firefly-engineering/quartermaster/worklog/internal/machine"
	"github.com/firefly-engineering/quartermaster/worklog/internal/machine/machinetest"
)

// With a vm configured, the default playpen, which reviews its runs, is checked too for each harness
// it can run that has no sandbox key: in an entry of its own, marked, beside the one of the harness on
// the host. Without one there is no such entry.
func TestPreflightsForReview(t *testing.T) {
	t.Parallel()
	minter := []string{"mint"}
	cfg := config.Config{
		Harness: map[string]config.Harness{
			"boxed":  {Kind: "claude", Sandbox: config.SandboxPlaypen},
			"claude": {Kind: "claude"},
			"pi":     {Kind: "omp"},
		},
		Account: map[string]config.Account{"claude": {ModelMinter: minter, GitHubMinter: minter}},
	}
	playpen, box, guest := environmenttest.New(t), environmenttest.New(t), environmenttest.New(t)
	for _, h := range []string{"boxed", "claude", "pi"} {
		playpen.Lack(h, []string{h + " lacks nix"}, []string{h + " is a script"})
	}
	guest.Lack("claude", []string{"no guest"}, nil)
	envs := environment.Set{Default: playpen, ByName: map[string]environment.Environment{"box": box, "guest": guest}}

	host := []HarnessPreflight{
		{Harness: "boxed", Failures: []string{"boxed lacks nix"}, Warnings: []string{"boxed is a script"}},
		{Harness: "claude"},
		{Harness: "pi"},
	}
	inBox := []HarnessPreflight{{Harness: "boxed", Environment: "box"}, {Harness: "claude", Environment: "box"}}
	for name, c := range map[string]struct {
		envs map[string]config.Environment
		want []HarnessPreflight
	}{
		"no environment": {nil, host},
		"no vm": {map[string]config.Environment{"box": {Kind: config.KindPlaypen}, "open": {Kind: config.KindHost}},
			append(host[:3:3], inBox...)},
		"a vm": {map[string]config.Environment{"box": {Kind: config.KindPlaypen}, "guest": {Kind: config.KindVM}},
			append(append(host[:3:3], HarnessPreflight{Harness: "claude", ReviewOnly: true,
				Failures: []string{"claude lacks nix"}, Warnings: []string{"claude is a script"}}),
				append(inBox[:2:2], HarnessPreflight{Harness: "boxed", Environment: "guest"},
					HarnessPreflight{Harness: "claude", Environment: "guest", Failures: []string{"no guest"}})...)},
	} {
		cfg := cfg
		cfg.Environment = c.envs
		if got := Preflights(t.Context(), cfg, envs); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s:\n got %+v\nwant %+v", name, got, c.want)
		}
	}
}

// The preflight has a line per configured machine, by name, and tells one that does not answer.
func TestPreflightMachines(t *testing.T) {
	t.Parallel()
	cfg := config.Config{Machine: map[string]config.Machine{"ash": {Capabilities: []string{"nix"}}, "shirka": {Rex: "shirka", WorkspaceRoot: "/work"}, "tuna": {Rex: "tuna", WorkspaceRoot: "/work"}}}
	m, silent := machinetest.New(nil), machinetest.New(nil)
	m.Mkdir("/work")
	m.Client = newFakeRex(t).Client()
	silent.Client = rex.Client{Run: func(context.Context, ...string) ([]byte, error) { return nil, errors.New("no route") }}
	got := PreflightMachines(t.Context(), cfg, nil, hosttools.Tools{Env: []string{"PATH=/none"}}, map[string]machine.Machine{"shirka": m, "tuna": silent})
	want := []MachinePreflight{
		{Machine: "ash", Failures: []string{"nix: nix not found on PATH (1 entries)"}},
		{Machine: "shirka"},
		{Machine: "tuna", Unanswered: true, Failures: []string{"its rex server does not answer: no route"}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got  %+v\nwant %+v", got, want)
	}
	if got := PreflightMachines(t.Context(), config.Config{}, nil, hosttools.Tools{}, nil); got != nil {
		t.Errorf("no machine: %+v", got)
	}
}
