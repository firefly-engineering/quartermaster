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
	for _, c := range []struct {
		name    string
		cfg     config.Config
		env     []string
		harness string
		want    []string
	}{
		{"all present", cfg("", "mint"), env, "glm", nil},
		{"unsandboxed", cfg("", "mint"), nil, "bare", nil},
		{"nothing on PATH", cfg("", "mint"), []string{"PATH=/nowhere:/none"}, "glm", []string{
			"harness glm: program claude not found on PATH (2 entries)",
			"harness glm: tool nix not found on PATH (2 entries)",
			"harness glm: playpen.command playpen not found on PATH (2 entries)",
			"harness glm: model_minter mint not found on PATH (2 entries)",
			"harness glm: github_minter mint not found on PATH (2 entries)",
		}},
		{"a script", cfg("wrapper", "mint"), env, "glm", []string{
			"harness glm: program " + script + " is a script, which playpen cannot run: name a binary",
		}},
		{"a symlink to a script", cfg(link, "mint"), env, "glm", []string{
			"harness glm: program " + link + " is a script, which playpen cannot run: name a binary",
		}},
		{"an absent path", cfg("", "/no/mint"), env, "glm", []string{"harness glm: model_minter /no/mint does not exist"}},
		{"a script as minter", cfg("", script), env, "glm", nil},
	} {
		if got := Preflight(c.cfg, c.env, c.harness); !slices.Equal(got, c.want) {
			t.Errorf("%s: got %q, want %q", c.name, got, c.want)
		}
	}
}
