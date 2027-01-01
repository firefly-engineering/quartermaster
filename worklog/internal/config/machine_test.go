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
	if len(cfg.Warnings) != 1 || !strings.Contains(cfg.Warnings[0], "set machine.ash.max instead (nothing reads it), or machine.ash.max_by.playpen to cap") {
		t.Errorf("warnings %q", cfg.Warnings)
	}
	for _, c := range []struct {
		repo             string
		pool, isolations []string
		environment      string // EnvironmentsOf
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
		if got := strings.Join(cfg.EnvironmentsOf(c.repo), " "); got != c.environment {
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

// What a sandboxed launch runs and is granted is its machine's: another one's own, else the program's name
// and nothing, and never a path of this machine.
func TestSandboxed(t *testing.T) {
	t.Parallel()
	cfg, err := Load(Options{Home: home, Config: write(t, strings.Replace(pools, "[harness.claude]\n", "[harness.claude]\nsandbox_command = \"/here/claude\"\nsandbox_toolchain = [\"/here/lib\"]\n", 1)+`
[machine.elm]
rex = "elm"
playpen_command = "playpen"
capabilities = ["playpen", "claude"]
[machine.elm.harness.claude]
sandbox_command = "/there/claude"
sandbox_toolchain = ["/there/lib"]
[machine.oak]
rex = "oak"
playpen_command = "playpen"
capabilities = ["playpen", "claude"]
[machine.oak.harness.claude]
sandbox_toolchain = ["/there/lib"]
`)})
	if err != nil {
		t.Fatal(err)
	}
	for machine, want := range map[string][]string{
		"": {"/here/claude", "/here/lib"}, "ash": {"/here/claude", "/here/lib"},
		"shirka": {"claude"}, "gone": {"claude"}, "elm": {"/there/claude", "/there/lib"}, "oak": {"claude", "/there/lib"},
	} {
		if program, toolchain := cfg.Sandboxed(machine, "claude"); !slices.Equal(append([]string{program}, toolchain...), want) {
			t.Errorf("on %q: %s with %q, want %q", machine, program, toolchain, want)
		}
	}
	// shirka offers no playpen, and elm names its own.
	if got := cfg.ByNameElsewhere(); len(got) != 1 || !strings.Contains(got[0], "harness claude: its sandboxed program /here/claude") || !strings.Contains(got[0], "set machine.oak.harness.claude.sandbox_command") {
		t.Errorf("by name: %q", got)
	}
	if got := cfg.UnreadElsewhere(); got != nil {
		t.Errorf("unread: %q", got)
	}
	h := cfg.Harness["claude"]
	h.SandboxCommand = "claude"
	cfg.Harness["claude"] = h
	if got := cfg.ByNameElsewhere(); got != nil {
		t.Errorf("a name here: %q", got)
	}
}

// The playpen executable of a launch is its machine's: another one's own whatever the environment, else the one
// here, an absolute path by its name alone.
func TestPlaypenOn(t *testing.T) {
	t.Parallel()
	cfg, err := Load(Options{Home: home, Config: write(t, pools+`
[playpen]
command = "~/bin/playpen"
[environment.own]
kind = "playpen"
command = "/here/own"
[environment.named]
kind = "playpen"
command = "nightly"
[machine.elm]
rex = "elm"
playpen_command = "/there/playpen"
capabilities = ["playpen", "claude"]
[machine.oak]
rex = "oak"
capabilities = ["playpen", "claude"]
`)})
	if err != nil {
		t.Fatal(err)
	}
	here := []string{home + "/bin/playpen", "/here/own", "nightly"}
	for machine, want := range map[string][]string{
		"": here, "ash": here, "elm": {"/there/playpen", "/there/playpen", "/there/playpen"}, "oak": {"playpen", "own", "nightly"},
	} {
		if got := []string{cfg.PlaypenOn(machine, ""), cfg.PlaypenOn(machine, "own"), cfg.PlaypenOn(machine, "named")}; !slices.Equal(got, want) {
			t.Errorf("on %q: %q, want %q", machine, got, want)
		}
	}
	// shirka offers no playpen, and elm names its own.
	got := strings.Join(cfg.ByNameElsewhere(), "\n")
	for _, want := range []string{
		"playpen.command " + home + "/bin/playpen is this machine's alone: a launch on machine oak looks up playpen on the PATH there; set machine.oak.playpen_command to say which",
		"environment.own.command /here/own is this machine's alone: a launch on machine oak looks up own on the PATH there",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("%s\nwant %s", got, want)
		}
	}
	if strings.Contains(got, "machine elm") || strings.Contains(got, "shirka") || strings.Contains(got, "nightly") {
		t.Errorf("by name: %s", got)
	}

	m := cfg.Machine["shirka"]
	m.PlaypenCommand = "playpen"
	cfg.Machine["shirka"] = m
	if got := cfg.UnreadElsewhere(); !slices.Equal(got, []string{`machine.shirka.playpen_command has no effect: machine.shirka.capabilities has no "playpen", nor "container"`}) {
		t.Errorf("unread: %q", got)
	}
}

// A harness table of a machine that starts no sandboxed launch of it is said to have no effect, and why.
func TestUnreadElsewhere(t *testing.T) {
	t.Parallel()
	const agy = "[harness.agy]\nkind = \"antigravity\"\n"
	for name, c := range map[string]struct{ capabilities, harness, want string }{
		"no playpen":        {`"host", "claude"`, "claude", `machine.elm.harness.claude has no effect: machine.elm.capabilities has no "playpen"`},
		"another harness":   {`"playpen", "agy"`, "claude", `machine.elm.harness.claude has no effect: machine.elm.capabilities has other harnesses and no "claude"`},
		"no minters":        {`"playpen", "agy"`, "agy", "machine.elm.harness.agy has no effect: harness agy cannot run on another machine: account.antigravity needs both"},
		"declared":          {`"playpen", "claude"`, "claude", ""},
		"no harness at all": {`"playpen"`, "claude", ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			cfg, err := Load(Options{Home: home, Config: write(t, pools+agy+"[machine.elm]\nrex = \"elm\"\ncapabilities = ["+c.capabilities+"]\n[machine.elm.harness."+c.harness+"]\nsandbox_toolchain = [\"/there\"]\n")})
			if err != nil {
				t.Fatal(err)
			}
			got := cfg.UnreadElsewhere()
			if c.want == "" && got != nil || c.want != "" && (len(got) != 1 || !strings.HasPrefix(got[0], c.want)) {
				t.Errorf("%q, want %q", got, c.want)
			}
		})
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
	if got := cfg.Candidate("").Capabilities; !slices.Equal(got, []string{"nix", "playpen", "vm", "container", "host", "claude", "pi"}) {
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
		"unknown capability":                 {"[machine.x]\nrex = \"x\"\ncapabilities = [\"gpu\"]\n", `machine."x".capabilities: "gpu" is not a capability the worklog knows; want one of linux, macos, x86_64, aarch64, nix, playpen, vm, container, host, claude, pi`},
		"a capability twice":                 {"[machine.x]\nrex = \"x\"\ncapabilities = [\"nix\", \"nix\"]\n", `"nix" is listed twice`},
		"unknown key":                        {"[machine.x]\ncpus = 3\n", "cpus"},
		"bad name":                           {"[machine.X]\nrex = \"x\"\n", "a machine name"},
		"a second main machine":              {"[machine.x]\n", `machine."x".rex is not set, nor is machine."ash".rex`},
		"one host twice":                     {"[machine.x]\nrex = \"shirka\"\n", `machine."shirka" is that host already`},
		"a flag for a host":                  {"[machine.x]\nrex = \"-S\"\n", "want the label of a rex host"},
		"negative max":                       {"[machine.x]\nrex = \"x\"\nmax = -1\n", "max is -1"},
		"a cap of an unknown kind":           {"[machine.x]\nrex = \"x\"\nmax_by = { gpu = 1 }\n", `machine."x".max_by: "gpu" is not an isolation the worklog knows; want one of playpen, vm, container, host`},
		"a negative cap of a kind":           {"[machine.x]\nrex = \"x\"\ncapabilities = [\"vm\"]\nmax_by = { vm = -1 }\n", `machine."x".max_by.vm is -1`},
		"a cap of a kind not offered":        {"[machine.x]\nrex = \"x\"\ncapabilities = [\"host\"]\nmax_by = { vm = 1 }\n", `machine."x".max_by.vm: the machine does not offer vm`},
		"a harness by its name":              {"[harness.linux]\nkind = \"omp\"\n", `"linux" is a capability of a machine already`},
		"unknown machine":                    {"[projects.\"o/r\"]\npool = [\"ash\", \"elm\"]\n", `projects."o/r".pool: "elm" names no [machine.elm] table`},
		"a machine twice":                    {"[projects.\"o/r\"]\npool = [\"ash\", \"ash\"]\n", `"ash" is listed twice`},
		"unknown isolation":                  {"[projects.\"o/r\"]\nisolation = [\"box\"]\n", `projects."o/r".isolation: "box" is not an isolation the worklog knows; want one of playpen, vm, container, host`},
		"no isolation":                       {"[projects.\"o/r\"]\nisolation = []\n", "isolation is empty"},
		"a vm of no environment":             {"[projects.\"o/r\"]\nisolation = [\"vm\"]\nenvironment = \"box\"\n", `"vm" needs the project's environment`},
		"stages, and the host":               {"[projects.\"o/r\"]\nisolation = [\"playpen\", \"host\"]\nstages = { review = {} }\n", `its isolation lists "host", which this machine, in its pool, offers`},
		"stages, and the host here or there": {"[projects.\"o/r\"]\npool = [\"shirka\", \"ash\"]\nisolation = [\"host\"]\nstages = { rework = {} }\n", `which this machine, in its pool, offers`},
		"a relative directory":               {"[machine.x]\nrex = \"x\"\nworkspace_root = \"~/w\"\n", `machine."x".workspace_root "~/w": want the absolute path`},
		"the whole machine":                  {"[machine.x]\nrex = \"x\"\nworkspace_root = \"/\"\n", "want the absolute path of a directory"},
		"a directory above it":               {"[machine.x]\nrex = \"x\"\nworkspace_root = \"/w/../x\"\n", "want the absolute path of a directory"},
		"a harness nobody configured":        {"[machine.x]\nrex = \"x\"\n[machine.x.harness.agy]\n", `machine."x".harness."agy" names no [harness.agy] table`},
		"a playpen in a home":                {"[machine.x]\nrex = \"x\"\nplaypen_command = \"~/playpen\"\n", `machine."x".playpen_command "~/playpen": want one word`},
		"a playpen with arguments":           {"[machine.x]\nrex = \"x\"\nplaypen_command = \"playpen -v\"\n", `playpen_command "playpen -v": want one word`},
		"a harness playpen cannot run":       {"[machine.x]\nrex = \"x\"\n[machine.x.harness.pi]\n", `machine."x".harness."pi" is for a claude or antigravity harness: playpen cannot run kind "omp"`},
		"a harness of this machine's":        {"[machine.ash.harness.claude]\nsandbox_command = \"claude\"\n", `machine."ash".harness."claude" is for a machine with a rex host`},
		"a program of two words":             {"[machine.x]\nrex = \"x\"\n[machine.x.harness.claude]\nsandbox_command = \"claude -p\"\n", `machine."x".harness."claude".sandbox_command "claude -p": want one word`},
		"a program in a home":                {"[machine.x]\nrex = \"x\"\n[machine.x.harness.claude]\nsandbox_command = \"~/claude\"\n", `sandbox_command "~/claude": want one word`},
		"a toolchain in a home":              {"[machine.x]\nrex = \"x\"\n[machine.x.harness.claude]\nsandbox_toolchain = [\"~/lib\"]\n", `sandbox_toolchain: "~/lib" is not an absolute path on that machine`},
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
	named := strings.Replace(pools, "[machine.ash]\n", "[machine.ash]\nplaypen_command = \"playpen\"\n", 1)
	if _, err := Load(Options{Home: home, Config: write(t, named)}); err == nil || !strings.Contains(err.Error(), "machine.\"ash\".playpen_command is for a machine with a rex host: this one's is playpen.command") {
		t.Errorf("err %v, want this machine's playpen refused", err)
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

// A machine's cap for a kind goes with it to its placement.
func TestMachineMaxBy(t *testing.T) {
	t.Parallel()
	cfg, err := Load(Options{Home: home, Config: write(t, pools+"[machine.ash.max_by]\nplaypen = 1\nhost = 0\n")})
	if err != nil {
		t.Fatal(err)
	}
	if m := cfg.Candidate("ash"); m.Max != 2 || !maps.Equal(m.MaxBy, map[string]int{"playpen": 1, "host": 0}) {
		t.Errorf("max %d, by kind %v", m.Max, m.MaxBy)
	}
}
