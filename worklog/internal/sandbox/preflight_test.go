package sandbox

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/firefly-engineering/quartermaster/internal/exectest"
	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/hosttools"
)

func TestPreflight(t *testing.T) {
	t.Parallel()
	bin := t.TempDir()
	for _, name := range []string{"claude", "nix", "playpen", "mint"} {
		if err := exectest.WriteExecutable(filepath.Join(bin, name), []byte("\x7fELF")); err != nil {
			t.Fatal(err)
		}
	}
	script := filepath.Join(bin, "wrapper")
	if err := exectest.WriteScript(script, "exit 0\n"); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(bin, "linked")
	if err := os.Symlink(script, link); err != nil {
		t.Fatal(err)
	}
	plain := filepath.Join(bin, "plain")
	if err := os.WriteFile(plain, []byte("\x7fELF"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := func(command, minter string) config.Config {
		return config.Config{
			Harness: map[string]config.Harness{
				"glm": {Kind: "claude", Command: command},
			},
			Account: map[string]config.Account{"claude": {ModelMinter: []string{minter}, GitHubMinter: []string{"mint"}}},
		}
	}
	env := []string{"PATH=" + bin}
	sandboxed := func(command, sandboxCommand string) config.Config {
		c := cfg(command, "mint")
		h := c.Harness["glm"]
		h.SandboxCommand = sandboxCommand
		c.Harness["glm"] = h
		return c
	}
	for _, c := range []struct {
		name    string
		cfg     config.Config
		env     []string
		harness string
		want    []string
		warns   []string
	}{
		{"all present", cfg("", "mint"), env, "glm", nil, nil},
		{"nothing on PATH", cfg("", "mint"), []string{"PATH=/nowhere:/none"}, "glm", []string{
			"harness glm: program claude not found on PATH (2 entries)",
			"harness glm: tool nix not found on PATH (2 entries)",
			"harness glm: playpen.command playpen not found on PATH (2 entries)",
			"harness glm: model_minter mint not found on PATH (2 entries)",
			"harness glm: github_minter mint not found on PATH (2 entries)",
		}, nil},
		{"a script", cfg("wrapper", "mint"), env, "glm", nil, []string{
			"harness glm: program " + script + " is a script: what it runs must lie under the harness's sandbox_toolchain, or the launch is refused",
		}},
		{"a symlink to a script", cfg(link, "mint"), env, "glm", nil, []string{
			"harness glm: program " + link + " is a script: what it runs must lie under the harness's sandbox_toolchain, or the launch is refused",
		}},
		{"an absent path", cfg("", "/no/mint"), env, "glm", []string{"harness glm: model_minter /no/mint does not exist"}, nil},
		{"a script as minter", cfg("", script), env, "glm", nil, nil},
		// command is only what runs unsandboxed: the launch's program is sandbox_command.
		{"sandbox_command over command", sandboxed("absent", script), env, "glm", nil, []string{
			"harness glm: program " + script + " is a script: what it runs must lie under the harness's sandbox_toolchain, or the launch is refused",
		}},
		{"an absent sandbox_command", sandboxed("claude", "/no/claude"), env, "glm", []string{"harness glm: program /no/claude does not exist"}, nil},
		{"not executable", cfg(plain, "mint"), env, "glm", []string{"harness glm: program " + plain + " is not an executable file"}, nil},
	} {
		b := boundary{cfg: c.cfg, command: "playpen", p: Playpen{Dir: "/state", Agents: "/agents", Host: hosttools.Tools{Env: c.env}}}
		ready := b.Preflight(t.Context(), c.harness)[0]
		got, warns := ready.Failures, ready.Warnings
		if !slices.Equal(got, c.want) || !slices.Equal(warns, c.warns) {
			t.Errorf("%s: got %q and %q, want %q and %q", c.name, got, warns, c.want, c.warns)
		}
	}
}

// Where another machine is configured, a sandboxed launch on this one is checked for its toolchain too, if its
// table declares the harness and playpen; a config with no other machine is checked as it was.
func TestPreflightToolchainHere(t *testing.T) {
	t.Parallel()
	bin := t.TempDir()
	for _, name := range []string{"claude", "nix", "playpen", "mint"} {
		if err := exectest.WriteExecutable(filepath.Join(bin, name), []byte("\x7fELF")); err != nil {
			t.Fatal(err)
		}
	}
	gone := filepath.Join(bin, "gone")
	all, away := []string{"playpen", "cl"}, config.Machine{Rex: "shirka"}
	for name, c := range map[string]struct {
		machines map[string]config.Machine
		want     []string
	}{
		"no machine":       {nil, nil},
		"this one alone":   {map[string]config.Machine{"ash": {Capabilities: all}}, nil},
		"with another":     {map[string]config.Machine{"ash": {Capabilities: all}, "shirka": away}, []string{"harness cl: sandbox_toolchain path " + gone + " does not exist on machine ash"}},
		"no playpen here":  {map[string]config.Machine{"ash": {Capabilities: []string{"cl"}}, "shirka": away}, nil},
		"no such harness":  {map[string]config.Machine{"ash": {Capabilities: []string{"playpen"}}, "shirka": away}, nil},
		"this one unnamed": {map[string]config.Machine{"shirka": away}, nil},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			b := boundary{cfg: config.Config{
				Harness: map[string]config.Harness{"cl": {Kind: "claude", Sandbox: config.SandboxPlaypen, SandboxToolchain: []string{bin, gone}}},
				Account: map[string]config.Account{"claude": {ModelMinter: []string{"mint"}, GitHubMinter: []string{"mint"}}},
				Machine: c.machines,
			}, command: "playpen", p: Playpen{Dir: "/state", Agents: "/agents", Host: hosttools.Tools{Env: []string{"PATH=" + bin}}}}
			if got := b.Preflight(t.Context(), "cl")[0].Failures; !slices.Equal(got, c.want) {
				t.Errorf("%q, want %q", got, c.want)
			}
		})
	}
}
