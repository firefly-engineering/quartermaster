package config

import (
	"slices"
	"strings"
	"testing"
)

// boxes is a config whose claude harness playpen can run, with no sandbox key: a project's
// environment alone says where it runs.
const boxes = `[harness.claude]
kind = "claude"
sandbox_args = ["--yes"]
[harness.pi]
kind = "omp"
[account.claude]
model_minter = ["mint"]
github_minter = ["mint"]
[[model]]
name = "m"
channels = [{ harness = "claude" }, { harness = "pi" }]
[tier_minimum]
default = "m"
[environment.box]
kind = "playpen"
max = 2
command = "~/bin/playpen"
[environment.open]
kind = "host"
[environment.far]
kind = "vm"
`

// A project's environment is its own, else its owner's, and decides for every harness; its needs
// are inherited likewise. Neither needs a sandbox key, so nothing warns.
func TestEnvironments(t *testing.T) {
	t.Parallel()
	cfg, err := Load(Options{Home: home, Config: write(t, boxes+`
[projects."o/*"]
environment = "box"
needs = ["nix"]
[projects."o/open"]
environment = "open"
[projects."o/none"]
needs = []
[projects."p/far"]
environment = "far"
`)})
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Warnings) != 0 {
		t.Errorf("warnings %q", cfg.Warnings)
	}
	for _, c := range []struct {
		repo, name           string
		needs                int
		claude, pi, canClaud bool // Boxed on each, CanBox on claude
		reviewer             string
		reviews              bool // CanReview on claude
	}{
		{"o/r", "box", 1, true, true, true, "box", true},
		{"o/*", "box", 1, true, true, true, "box", true},
		{"o/none", "box", 0, true, true, true, "box", true},
		{"o/open", "open", 1, false, false, false, "", true},
		{"p/far", "far", 0, true, true, true, "", true},
		{"x/y", "", 0, false, false, false, "", false},
	} {
		name, _ := cfg.EnvironmentOf(c.repo)
		if n := len(cfg.Projects.Project(c.repo).Needs); name != c.name || n != c.needs {
			t.Errorf("%s: environment %q, %d needs", c.repo, name, n)
		}
		if a, b, d := cfg.Boxed(c.repo, "claude"), cfg.Boxed(c.repo, "pi"), cfg.CanBox(c.repo, "claude"); a != c.claude || b != c.pi || d != c.canClaud {
			t.Errorf("%s: boxed on claude %v, on pi %v, can be on claude %v", c.repo, a, b, d)
		}
		if got := cfg.ReviewEnvironment(name); got != c.reviewer {
			t.Errorf("%s: reviewed in %q, want %q", c.repo, got, c.reviewer)
		}
		if got := cfg.CanReview(c.repo, "claude"); got != c.reviews {
			t.Errorf("%s: reviewed on claude %v", c.repo, got)
		}
		if cfg.CanBox(c.repo, "pi") || cfg.CanReview(c.repo, "pi") {
			t.Errorf("%s: pi, which playpen cannot run, can be boxed", c.repo)
		}
	}
	if got := cfg.RunAccounts("o/r"); !slices.Equal(got, []string{"claude"}) {
		t.Errorf("o/r may run on %q", got)
	}
	if got := cfg.RunAccounts("o/open"); !slices.Equal(got, []string{"claude", "omp"}) {
		t.Errorf("o/open may run on %q", got)
	}
	if box, none := cfg.PlaypenCommand("box"), cfg.PlaypenCommand(""); box != home+"/bin/playpen" || none != "playpen" {
		t.Errorf("playpen is %q in box, %q in none", box, none)
	}
}

func TestEnvironmentErrors(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct{ body, want string }{
		"no kind":       {boxes + "[environment.x]\n", `environment."x".kind ""`},
		"unknown kind":  {boxes + "[environment.x]\nkind = \"docker\"\n", `want "playpen", "vm" or "host"`},
		"unknown key":   {boxes + "[environment.x]\nkind = \"vm\"\nimage = \"i\"\n", "image"},
		"bad name":      {boxes + "[environment.X]\nkind = \"host\"\n", "environment name"},
		"negative max":  {boxes + "[environment.x]\nkind = \"host\"\nmax = -1\n", "max is -1"},
		"host command":  {boxes + "[environment.x]\nkind = \"host\"\ncommand = \"p\"\n", "is for a playpen environment"},
		"no such table": {boxes + "[projects.\"o/r\"]\nenvironment = \"nope\"\n", `projects."o/r".environment: "nope" names no`},
		"unknown need":  {boxes + "[projects.\"o/*\"]\nneeds = [\"gpu\"]\n", `projects."o/*".needs: "gpu"`},
		"stages on the host": {boxes + "[projects.\"o/*\"]\nenvironment = \"box\"\nstages = { review = { rounds = 2 } }\n" +
			"[projects.\"o/r\"]\nenvironment = \"open\"\n", `projects."o/r": its runs have stages`},
		"no channel playpen can run": {strings.Replace(boxes, `github_minter = ["mint"]`, "", 1) +
			"[projects.\"o/r\"]\nenvironment = \"box\"\n", `its environment "box" can run`},
		"sandbox_args with nothing sandboxed": {"[harness.claude]\nkind = \"claude\"\nsandbox_args = [\"-y\"]\n", "set sandbox"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if _, err := Load(Options{Home: home, Config: write(t, c.body)}); err == nil || !strings.Contains(err.Error(), c.want) {
				t.Errorf("err %v, want %q", err, c.want)
			}
		})
	}
}

// The sandbox key is warned of once for the whole config, and works as before.
func TestSandboxDeprecated(t *testing.T) {
	t.Parallel()
	two := strings.Replace(boxes, "kind = \"claude\"\n", "kind = \"claude\"\nsandbox = \"playpen\"\n", 1) +
		"[harness.agy]\nkind = \"antigravity\"\nsandbox = \"playpen\"\n" +
		"[account.antigravity]\nmodel_minter = [\"mint\"]\ngithub_minter = [\"mint\"]\n"
	cfg, err := Load(Options{Home: home, Config: write(t, two)})
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Warnings) != 1 || !strings.Contains(cfg.Warnings[0], "harness.agy.sandbox, harness.claude.sandbox") ||
		!strings.Contains(cfg.Warnings[0], "[environment.<name>]") {
		t.Errorf("warnings %q", cfg.Warnings)
	}
	if !cfg.Boxed("o/r", "claude") || cfg.Boxed("o/r", "pi") {
		t.Error("a project that names no environment does not follow the sandbox key")
	}
}
