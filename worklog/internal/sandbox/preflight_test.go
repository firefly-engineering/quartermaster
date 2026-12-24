package sandbox

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/firefly-engineering/quartermaster/internal/exectest"
	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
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
			Playpen: config.Playpen{Command: "playpen"},
			Harness: map[string]config.Harness{
				"glm":  {Kind: "claude", Command: command, Sandbox: config.SandboxPlaypen},
				"bare": {Kind: "claude", Command: "absent"},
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
		{"unsandboxed", cfg("", "mint"), nil, "bare", nil, nil},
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
		got, warns := Preflight(c.cfg, c.env, c.harness)
		if !slices.Equal(got, c.want) || !slices.Equal(warns, c.warns) {
			t.Errorf("%s: got %q and %q, want %q and %q", c.name, got, warns, c.want, c.warns)
		}
	}
}
