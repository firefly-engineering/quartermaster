package config

import (
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/firefly-engineering/quartermaster/internal/quota"
	"github.com/firefly-engineering/quartermaster/worklog/internal/environment"
)

// pools is boxes with a machine that is this one and one that is not.
const pools = boxes + `[machine.ash]
capabilities = ["macos", "aarch64", "nix", "playpen", "host", "claude"]
max = 2
[machine.shirka]
rex = "shirka"
capabilities = ["linux", "x86_64", "nix", "host"]
`

// A project's pool, needs and isolations are its own, else its owner's; with none it has this machine
// and the isolation of the environment it names.
func TestMachines(t *testing.T) {
	t.Parallel()
	cfg, err := Load(Options{Home: home, Config: write(t, pools+`
[projects."o/*"]
pool = ["shirka", "ash"]
isolation = ["playpen", "host"]
needs = ["nix"]
environment = "box"
[projects."o/near"]
pool = []
isolation = ["host"]
[projects."p/*"]
isolation = ["host"]
[projects."p/r"]
environment = "open"
[projects."p/boxed"]
environment = "box"
[projects."q/r"]
isolation = ["playpen"]
`)})
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Warnings) != 1 || !strings.Contains(cfg.Warnings[0], "set machine.ash.max instead (nothing reads it)") {
		t.Errorf("warnings %q", cfg.Warnings)
	}
	for _, c := range []struct {
		repo             string
		pool, isolations []string
		environment      string // EnvironmentOf
		place            string // of a run not claimed yet
		boxed            bool   // on claude, with no sandbox key
	}{
		{"o/r", []string{"shirka", "ash"}, []string{"playpen", "host"}, "box", "box", true},
		{"o/near", []string{"ash"}, []string{"host"}, "", environment.None, false},
		{"p/r", []string{"ash"}, []string{"host"}, "open", "open", false},
		{"p/boxed", []string{"ash"}, []string{"playpen"}, "box", "box", true}, // its own, over its owner's isolation
		{"q/r", []string{"ash"}, []string{"playpen"}, "", environment.BySandbox, true},
		{"x/y", []string{"ash"}, nil, "", "", false},
	} {
		if got := cfg.Pool(c.repo); !slices.Equal(got, c.pool) {
			t.Errorf("%s: pool %q", c.repo, got)
		}
		if got := cfg.Isolations(c.repo); !slices.Equal(got, c.isolations) {
			t.Errorf("%s: isolations %q", c.repo, got)
		}
		if got, _ := cfg.EnvironmentOf(c.repo); got != c.environment {
			t.Errorf("%s: environment %q", c.repo, got)
		}
		if p := cfg.Place(c.repo, ""); p.Name != c.place || p.Boxed("claude") != c.boxed {
			t.Errorf("%s: works in %q, boxed %v", c.repo, p.Name, p.Boxed("claude"))
		}
	}
	// The harnesses a machine declares, and all of them for one that declares none; but on another
	// machine than this, those alone that can be handed their tokens there.
	bare := cfg
	bare.Machine = map[string]Machine{"ash": {}}
	if a, b, c := cfg.Candidate("ash").Harnesses, bare.Candidate("ash").Harnesses, cfg.Candidate("shirka").Harnesses; !slices.Equal(a, []string{"claude"}) || !slices.Equal(b, []string{"claude", "pi"}) || !slices.Equal(c, []string{"claude"}) {
		t.Errorf("runs start on %q, %q and %q", a, b, c)
	}
	agy := cfg
	agy.Harness = maps.Clone(cfg.Harness)
	agy.Harness["agy"] = Harness{Kind: quota.KindAntigravity, Account: "claude"}
	agy.Machine = map[string]Machine{"shirka": {Rex: "shirka"}}
	if m := agy.Candidate("shirka"); !slices.Equal(m.HarnessesIn(KindPlaypen), []string{"agy", "claude"}) || !slices.Equal(m.HarnessesIn(KindHost), []string{"claude"}) {
		t.Errorf("there, runs start on %q in a playpen and on %q on the host", m.HarnessesIn(KindPlaypen), m.HarnessesIn(KindHost))
	}
	for name, want := range map[string]bool{"": false, "ash": false, "shirka": true, "gone": true} {
		if got := cfg.Elsewhere(name); got != want {
			t.Errorf("a run on %q is elsewhere: %v", name, got)
		}
	}
	if a, b := cfg.ClaimOf("o/r", KindPlaypen), cfg.ClaimOf("o/r", KindHost); a != "box" || b != environment.None {
		t.Errorf("claims %q and %q", a, b)
	}
	if both, one := cfg.RunAccounts("o/r", []string{KindHost}), cfg.RunAccounts("o/r", cfg.Isolations("o/r")); !slices.Equal(both, []string{"claude", "omp"}) || !slices.Equal(one, []string{"claude"}) {
		t.Errorf("accounts %q on the host, %q where it may be a playpen", both, one)
	}
}

// With no machine every run is on this one, which has a name for nothing and nobody said is a Mac.
func TestNoMachines(t *testing.T) {
	t.Parallel()
	cfg, err := Load(Options{Home: home, Config: write(t, boxes)})
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.Pool("o/r"); !slices.Equal(got, []string{""}) || cfg.Machined("o/r") || cfg.Placed("o/r") {
		t.Errorf("pool %q, machined %v, placed %v", got, cfg.Machined("o/r"), cfg.Placed("o/r"))
	}
	if got := cfg.Candidate("").Capabilities; !slices.Equal(got, []string{"nix", "playpen", "vm", "host", "claude", "pi"}) {
		t.Errorf("this machine has %q", got)
	}
}

// Stages go with a host that is another machine's alone: its runs are published from here, as those in a
// boundary are, and only a bare run on this machine goes through none.
func TestStagesOnAnotherHost(t *testing.T) {
	t.Parallel()
	for name, body := range map[string]string{
		"that machine alone": pools + "[projects.\"o/r\"]\npool = [\"shirka\"]\nisolation = [\"host\"]\n",
		"its owner's":        pools + "[projects.\"o/*\"]\npool = [\"shirka\"]\nisolation = [\"host\"]\n[projects.\"o/r\"]\n",
		"a playpen here, the host there": strings.Replace(pools, `"playpen", "host", "claude"`, `"playpen", "claude"`, 1) +
			"[projects.\"o/r\"]\npool = [\"ash\", \"shirka\"]\nisolation = [\"playpen\", \"host\"]\n",
	} {
		cfg, err := Load(Options{Home: home, Config: write(t, body+"stages = { rework = {}, review = {} }\n")})
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if st := cfg.StagesFor("o/r"); st.Rework == nil || st.Review == nil {
			t.Errorf("%s: stages %+v", name, st)
		}
	}
}

// The new runs of a project with an identity get no bare host, so stages go with a project that accepts it,
// whatever would run them there; and its rework's tier is held to a boundary, not to another machine's host.
func TestNewRunsOfAnIdentity(t *testing.T) {
	t.Parallel()
	const work = `[identity.work]
gh_config_dir = "/gh/work"
name = "W"
email = "w@example.com"
signing_key = "key"
`
	const stages = "stages = { rework = { tier = \"design\" }, review = {} }\n"
	for name, c := range map[string]struct {
		project    string
		isolations []string
		none       bool
	}{
		"the host here, too":    {"[projects.\"o/r\"]\nisolation = [\"playpen\", \"host\"]\n", []string{"playpen"}, false},
		"the host here, first":  {"[projects.\"o/r\"]\nisolation = [\"host\", \"playpen\"]\n", []string{"playpen"}, false},
		"the host there, first": {"[projects.\"o/r\"]\npool = [\"shirka\"]\nisolation = [\"host\", \"playpen\"]\n", []string{"playpen"}, false},
		"its owner's host":      {"[projects.\"o/*\"]\nisolation = [\"host\"]\n[projects.\"o/r\"]\n", []string{}, true},
		"the host there alone":  {"[projects.\"o/r\"]\npool = [\"shirka\"]\nisolation = [\"host\"]\n", []string{}, true},
		"a host environment":    {"[projects.\"o/r\"]\nenvironment = \"open\"\n", []string{}, true},
		"a playpen environment": {"[projects.\"o/r\"]\nenvironment = \"box\"\n", []string{"playpen"}, false},
	} {
		cfg, err := Load(Options{Home: home, Config: write(t, pools+work+c.project+"identity = \"work\"\n"+stages)})
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		runs := cfg.NewRuns("o/r")
		if !runs.Bounded || !slices.Equal(runs.Isolations, c.isolations) || runs.None() != c.none || runs.On(KindHost, "claude") || !runs.On(KindPlaypen, "claude") {
			t.Errorf("%s: %q, bounded %v, none %v", name, runs.Isolations, runs.Bounded, runs.None())
		}
		if all := runs.Accepted(); !slices.Equal(all.Isolations, cfg.Isolations("o/r")) || !all.On(KindHost, "claude") {
			t.Errorf("%s: accepted %q", name, all.Isolations)
		}
	}
	// Its rework goes to a playpen, which the harness must be able to run in.
	body := strings.Replace(pools, "github_minter = [\"mint\"]\n", "", 1) + work +
		"[projects.\"o/r\"]\npool = [\"shirka\"]\nisolation = [\"host\", \"vm\"]\nenvironment = \"far\"\nidentity = \"work\"\n" + stages
	if _, err := Load(Options{Home: home, Config: write(t, body)}); err == nil || !strings.Contains(err.Error(), "stages.rework: no model that may run tier design has a channel on a harness that is sandboxed there") {
		t.Errorf("err %v, want its rework held to a boundary", err)
	}
}

func TestMachineErrors(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct{ body, want string }{
		"unknown capability":                 {"[machine.x]\nrex = \"x\"\ncapabilities = [\"gpu\"]\n", `machine."x".capabilities: "gpu" is not a capability the worklog knows; want one of linux, macos, x86_64, aarch64, nix, playpen, vm, host, claude, pi`},
		"a capability twice":                 {"[machine.x]\nrex = \"x\"\ncapabilities = [\"nix\", \"nix\"]\n", `"nix" is listed twice`},
		"unknown key":                        {"[machine.x]\ncpus = 3\n", "cpus"},
		"bad name":                           {"[machine.X]\nrex = \"x\"\n", "a machine name"},
		"a second main machine":              {"[machine.x]\n", `machine."x".rex is not set, nor is machine."ash".rex`},
		"one host twice":                     {"[machine.x]\nrex = \"shirka\"\n", `machine."shirka" is that host already`},
		"a flag for a host":                  {"[machine.x]\nrex = \"-S\"\n", "want the label of a rex host"},
		"negative max":                       {"[machine.x]\nrex = \"x\"\nmax = -1\n", "max is -1"},
		"a harness by its name":              {"[harness.linux]\nkind = \"omp\"\n", `"linux" is a capability of a machine already`},
		"unknown machine":                    {"[projects.\"o/r\"]\npool = [\"ash\", \"elm\"]\n", `projects."o/r".pool: "elm" names no [machine.elm] table`},
		"a machine twice":                    {"[projects.\"o/r\"]\npool = [\"ash\", \"ash\"]\n", `"ash" is listed twice`},
		"unknown isolation":                  {"[projects.\"o/r\"]\nisolation = [\"box\"]\n", `projects."o/r".isolation: "box" is not an isolation the worklog knows; want one of playpen, vm, host`},
		"no isolation":                       {"[projects.\"o/r\"]\nisolation = []\n", "isolation is empty"},
		"a vm of no environment":             {"[projects.\"o/r\"]\nisolation = [\"vm\"]\nenvironment = \"box\"\n", `"vm" needs the project's environment`},
		"stages, and the host":               {"[projects.\"o/r\"]\nisolation = [\"playpen\", \"host\"]\nstages = { review = {} }\n", `its isolation lists "host", which this machine, in its pool, offers`},
		"stages, and the host here or there": {"[projects.\"o/r\"]\npool = [\"shirka\", \"ash\"]\nisolation = [\"host\"]\nstages = { rework = {} }\n", `which this machine, in its pool, offers`},
		"a relative directory":               {"[machine.x]\nrex = \"x\"\nworkspace_root = \"~/w\"\n", `machine."x".workspace_root "~/w": want the absolute path`},
		"the whole machine":                  {"[machine.x]\nrex = \"x\"\nworkspace_root = \"/\"\n", "want the absolute path of a directory"},
		"a directory above it":               {"[machine.x]\nrex = \"x\"\nworkspace_root = \"/w/../x\"\n", "want the absolute path of a directory"},
		"label prefix":                       {"[dispatch]\nneeds_label_prefix = \"a\\nb\"\n", "dispatch.needs_label_prefix"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if _, err := Load(Options{Home: home, Config: write(t, pools+c.body)}); err == nil || !strings.Contains(err.Error(), c.want) {
				t.Errorf("err %v, want %q", err, c.want)
			}
		})
	}
	rooted := strings.Replace(pools, "[machine.ash]\n", "[machine.ash]\nworkspace_root = \"/w\"\n", 1)
	if _, err := Load(Options{Home: home, Config: write(t, rooted)}); err == nil || !strings.Contains(err.Error(), "machine.\"ash\".workspace_root is for a machine with a rex host") {
		t.Errorf("err %v, want this machine's directory refused", err)
	}
	bare := strings.Replace(pools, "github_minter = [\"mint\"]\n", "", 1)
	for stage, want := range map[string]string{
		"review = {}":                    "stages.review: no model that may run tier quality-review has a channel on a harness that playpen can run",
		"rework = { tier = \"design\" }": "stages.rework: no model that may run tier design has a channel on a harness that can work on another machine",
	} {
		body := bare + "[projects.\"o/r\"]\npool = [\"shirka\"]\nisolation = [\"host\"]\nstages = { " + stage + " }\n"
		if _, err := Load(Options{Home: home, Config: write(t, body)}); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("err %v, want %q", err, want)
		}
	}
	if _, err := Load(Options{Home: home, Config: write(t, bare+"[projects.\"o/r\"]\nisolation = [\"playpen\"]\n")}); err == nil || !strings.Contains(err.Error(), "a playpen, which its isolation accepts, can run") {
		t.Errorf("err %v, want no channel for its playpen", err)
	}
}
