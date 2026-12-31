package config

import (
	"slices"
	"strings"
	"testing"

	"github.com/firefly-engineering/quartermaster/worklog/internal/environment"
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
// are inherited likewise. Neither needs a sandbox key, so nothing warns of one.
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
	if len(cfg.Warnings) != 1 || !strings.HasPrefix(cfg.Warnings[0], "environment.box.max is deprecated") {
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
		name := strings.Join(cfg.EnvironmentsOf(c.repo), " ")
		if n := len(cfg.Projects.Project(c.repo).Needs); name != c.name || n != c.needs {
			t.Errorf("%s: environment %q, %d needs", c.repo, name, n)
		}
		if a, b, d := cfg.Boxed(c.repo, "claude"), cfg.Boxed(c.repo, "pi"), cfg.CanBox(c.repo, "claude"); a != c.claude || b != c.pi || d != c.canClaud {
			t.Errorf("%s: boxed on claude %v, on pi %v, can be on claude %v", c.repo, a, b, d)
		}
		if got := cfg.ReviewEnvironment(name); got != c.reviewer {
			t.Errorf("%s: reviewed in %q, want %q", c.repo, got, c.reviewer)
		}
		if got := cfg.Place(c.repo, "").CanReview("claude"); got != c.reviews {
			t.Errorf("%s: reviewed on claude %v", c.repo, got)
		}
		if cfg.CanBox(c.repo, "pi") || cfg.Place(c.repo, "").CanReview("pi") {
			t.Errorf("%s: pi, which playpen cannot run, can be boxed", c.repo)
		}
	}
	if got := cfg.RunAccounts("o/r", cfg.Isolations("o/r")); !slices.Equal(got, []string{"claude"}) {
		t.Errorf("o/r may run on %q", got)
	}
	if got := cfg.RunAccounts("o/open", cfg.Isolations("o/open")); !slices.Equal(got, []string{"claude", "omp"}) {
		t.Errorf("o/open may run on %q", got)
	}
	if box, none := cfg.PlaypenCommand("box"), cfg.PlaypenCommand(""); box != home+"/bin/playpen" || none != "playpen" {
		t.Errorf("playpen is %q in box, %q in none", box, none)
	}
}

// The default environment is that of every project that neither names one nor has an owner that does, one
// no table covers included, and leaves each `isolation` in force.
func TestDefaultEnvironment(t *testing.T) {
	t.Parallel()
	cfg, err := Load(Options{Home: home, Config: write(t, strings.Replace(boxes, "kind = \"omp\"\n", "kind = \"claude\"\naccount = \"claude\"\nsandbox = \"playpen\"\n", 1)+`
[projects]
environment = "box"
[projects."o/*"]
environment = "far"
[projects."o/open"]
environment = "open"
[projects."h/*"]
isolation = ["host"]
[projects."h/own"]
environment = "box"
[projects."h/bare"]
needs = []
[projects."p/both"]
isolation = ["host", "playpen"]
[projects."p/boxed"]
isolation = ["playpen"]
`)})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ repo, name, claim string }{
		{"x/y", "box", "box"},
		{AnyRepo, "box", "box"},
		{"o/r", "far", "far"},
		{"o/open", "open", "open"},
		{"h/r", "", environment.None},
		{"h/bare", "", environment.None},
		{"h/own", "box", "box"},
		{"p/both", "box", environment.None},
		{"p/boxed", "box", "box"},
	} {
		if name := strings.Join(cfg.EnvironmentsOf(c.repo), " "); name != c.name {
			t.Errorf("%s: environment %q, want %q", c.repo, name, c.name)
		}
		// pi sets sandbox, which the default wins over as a named one does.
		for _, harness := range []string{"claude", "pi"} {
			if got := cfg.Place(c.repo, "").Claim(harness); got != c.claim {
				t.Errorf("%s on %s: claims %q, want %q", c.repo, harness, got, c.claim)
			}
		}
	}
	if keys := cfg.Projects.Keys(); slices.Contains(keys, "environment") || slices.Contains(keys, AnyRepo) {
		t.Errorf("the default is a project table: %q", keys)
	}
}

func TestEnvironmentErrors(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct{ body, want string }{
		"no kind":                 {boxes + "[environment.x]\n", `environment."x".kind ""`},
		"unknown kind":            {boxes + "[environment.x]\nkind = \"docker\"\n", "want one of playpen, vm, container, host"},
		"unknown key":             {boxes + "[environment.x]\nkind = \"vm\"\nimage = \"i\"\n", "image"},
		"vm key":                  {boxes + "[environment.x]\nkind = \"playpen\"\nmemory_gb = 8\n", `memory_gb is for an environment of kind "vm"`},
		"vm key in a container":   {boxes + "[environment.x]\nkind = \"container\"\nssh_user = \"a\"\n", `ssh_user is for an environment of kind "vm", not "container"`},
		"base of a playpen":       {boxes + "[environment.x]\nkind = \"playpen\"\nbase = \"path:/g#a\"\n", `base is for an environment of kind "vm" or "container"`},
		"container base, no name": {boxes + "[environment.x]\nkind = \"container\"\nbase = \"path:/g\"\n", "one of the flake's packages"},
		"empty vm key":            {boxes + "[environment.x]\nkind = \"host\"\nbuilders = \"\"\n", `builders is for an environment of kind "vm"`},
		"base, no name":           {boxes + "[environment.x]\nkind = \"vm\"\nbase = \"path:/g\"\n", "want <flake>#<name>"},
		"base, a path":            {boxes + "[environment.x]\nkind = \"vm\"\nbase = \"path:/g#a.b\"\n", "want <flake>#<name>"},
		"base, ./":                {boxes + "[environment.x]\nkind = \"vm\"\nbase = \"./g#a\"\n", "its absolute path"},
		"base, ~":                 {boxes + "[environment.x]\nkind = \"vm\"\nbase = \"~/g#a\"\n", "its absolute path"},
		"base, path:":             {boxes + "[environment.x]\nkind = \"vm\"\nbase = \"path:g#a\"\n", "its absolute path"},
		"base, file:":             {boxes + "[environment.x]\nkind = \"vm\"\nbase = \"git+file:g?ref=a:b#a\"\n", "its absolute path"},
		"base, no path":           {boxes + "[environment.x]\nkind = \"vm\"\nbase = \"?dir=g#a\"\n", "its absolute path"},
		"relative key":            {boxes + "[environment.x]\nkind = \"vm\"\nssh_key = \"key\"\n", "environment.x.ssh_key"},
		"ssh user":                {boxes + "[environment.x]\nkind = \"vm\"\nssh_user = \"-oX\"\n", "want a login"},
		"no memory":               {boxes + "[environment.x]\nkind = \"vm\"\nmemory_gb = -1\n", "memory_gb is -1"},
		"no disk":                 {boxes + "[environment.x]\nkind = \"vm\"\ndisk_gb = -1\n", "disk_gb is -1"},
		"bad name":                {boxes + "[environment.X]\nkind = \"host\"\n", "environment name"},
		"negative max":            {boxes + "[environment.x]\nkind = \"host\"\nmax = -1\n", "max is -1"},
		"host command":            {boxes + "[environment.x]\nkind = \"host\"\ncommand = \"p\"\n", "is for an environment that playpen launches"},
		"no such table":           {boxes + "[projects.\"o/r\"]\nenvironment = \"nope\"\n", `projects."o/r".environment: "nope" names no`},
		"no such default":         {boxes + "[projects]\nenvironment = \"nope\"\n", `projects.environment: "nope" names no [environment.nope] table`},
		"default not a string":    {boxes + "[projects.environment]\nkind = \"host\"\n", "projects.environment"},
		"an empty list":           {boxes + "[projects.\"o/r\"]\nenvironment = []\n", `projects."o/r".environment is empty`},
		"an empty list, over its owner's": {boxes + "[projects.\"o/*\"]\nenvironment = \"box\"\n[projects.\"o/r\"]\nenvironment = []\n",
			`projects."o/r".environment is empty`},
		"an empty default":        {boxes + "[projects]\nenvironment = []\n", `projects.environment is empty`},
		"no such table in a list": {boxes + "[projects.\"o/*\"]\nenvironment = [\"box\", \"nope\"]\n", `projects."o/*".environment: "nope" names no`},
		"a repeat":                {boxes + "[projects]\nenvironment = [\"box\", \"box\"]\n", `projects.environment: "box" is listed twice`},
		"two of one kind": {boxes + "[environment.crate]\nkind = \"playpen\"\n[projects.\"o/r\"]\nenvironment = [\"box\", \"open\", \"crate\"]\n",
			`projects."o/r".environment: "box" and "crate" are both of kind "playpen"`},
		"an isolation of no listed kind": {boxes + "[projects.\"o/r\"]\nenvironment = [\"box\", \"far\"]\nisolation = [\"container\", \"vm\"]\n",
			`projects."o/r".isolation: "container" needs`},
		"a list of no strings": {boxes + "[projects.\"o/r\"]\nenvironment = [1]\n", "environment"},
		"stages on a host of a list": {boxes + "[projects.\"o/r\"]\nenvironment = [\"box\", \"open\"]\nstages = { review = { rounds = 2 } }\n",
			`projects."o/r": its runs have stages`},
		"no channel a listed playpen can run": {strings.Replace(boxes, `github_minter = ["mint"]`, "", 1) +
			"[projects.\"o/r\"]\nenvironment = [\"open\", \"box\"]\n", `its environment "box" can run`},
		"stages on the default host": {boxes + "[projects]\nenvironment = \"open\"\n[projects.\"o/*\"]\nstages = { review = { rounds = 2 } }\n",
			`projects."o/*": its runs have stages`},
		"no channel the default can run": {strings.Replace(boxes, `github_minter = ["mint"]`, "", 1) +
			"[projects]\nenvironment = \"box\"\n", `the default environment "box" can run`},
		"unknown need": {boxes + "[projects.\"o/*\"]\nneeds = [\"gpu\"]\n", `projects."o/*".needs: "gpu"`},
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

// A harness's sandbox_* keys have a use as soon as one environment is no host: a vm's runs are
// reviewed in the default playpen.
func TestSandboxKeysNeedABoundary(t *testing.T) {
	t.Parallel()
	for _, key := range []string{`sandbox_command = "/opt/claude"`, `sandbox_toolchain = ["/opt/agy"]`, `sandbox_args = ["-y"]`} {
		harness := "[harness.claude]\nkind = \"claude\"\n" + key + "\n"
		for env, ok := range map[string]bool{
			"":                                      false,
			"[environment.open]\nkind = \"host\"\n": false,
			"[environment.box]\nkind = \"playpen\"\n":    true,
			"[environment.guest]\nkind = \"vm\"\n":       true,
			"[environment.ship]\nkind = \"container\"\n": true,
		} {
			_, err := Load(Options{Home: home, Config: write(t, harness+env)})
			name, _, _ := strings.Cut(key, " ")
			if ok && err != nil {
				t.Errorf("%s with %q: %v", name, env, err)
			}
			if !ok && (err == nil || !strings.Contains(err.Error(), "harness.claude."+name) || !strings.Contains(err.Error(), `"playpen", "vm" or "container", or set sandbox`)) {
				t.Errorf("%s with %q: err %v, want it refused", name, env, err)
			}
		}
	}
}

// A vm's keys are read, its key's path expanded and its disk given a size; Missing names those left out.
func TestVMEnvironment(t *testing.T) {
	t.Parallel()
	cfg, err := Load(Options{Home: home, Config: write(t, boxes+`
[environment.guest]
kind = "vm"
base = "github:me/guests#agent"
ssh_key = "~/.ssh/guest"
ssh_user = "devbox"
memory_gb = 8
builders = ""
`)})
	if err != nil {
		t.Fatal(err)
	}
	e := cfg.Environment["guest"]
	if len(e.Missing()) != 0 || e.SSHKey != home+"/.ssh/guest" || e.Disk() != 80 || e.Builders == nil {
		t.Errorf("environment %+v lacks %q", e, e.Missing())
	}
	if got := cfg.Environment["far"].Missing(); !slices.Equal(got, []string{"base", "ssh_key", "ssh_user", "memory_gb"}) {
		t.Errorf("an empty one lacks %q", got)
	}
	if got := cfg.Environment["box"].Missing(); len(got) != 0 {
		t.Errorf("a playpen lacks %q", got)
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
	if len(cfg.Warnings) != 2 || !strings.Contains(cfg.Warnings[0], "harness.agy.sandbox, harness.claude.sandbox") ||
		!strings.Contains(cfg.Warnings[0], "[environment.<name>]") ||
		!strings.Contains(cfg.Warnings[0], "`environment = \"<name>\"` in [projects]") {
		t.Errorf("warnings %q", cfg.Warnings)
	}
	if !cfg.Boxed("o/r", "claude") || cfg.Boxed("o/r", "pi") {
		t.Error("a project that names no environment does not follow the sandbox key")
	}
}

// Where a claimed run works is what its record keeps, whatever its project names since, on the harnesses
// playpen can run once its place is known; a claim records it, a name or why there is none.
func TestPlace(t *testing.T) {
	t.Parallel()
	cfg := Config{
		Account:     map[string]Account{"claude": {ModelMinter: []string{"m"}, GitHubMinter: []string{"m"}}},
		Harness:     map[string]Harness{"claude": {Kind: "claude"}, "keyed": {Kind: "claude", Sandbox: SandboxPlaypen}},
		Environment: map[string]Environment{"box": {Kind: KindPlaypen}, "open": {Kind: KindHost}},
		Projects:    Projects{Repos: map[string]Project{"o/box": {Environment: EnvironmentNames{"box"}}, "o/open": {Environment: EnvironmentNames{"open"}}}},
	}
	for _, c := range []struct {
		repo, claimed         string
		name                  string
		claude, keyed         bool   // Boxed on each
		canClaude, canKeyed   bool   // CanBox on each
		review                bool   // CanReview on claude
		reviewer              string // ReviewEnvironment
		claimClaude, claimKey string
		kind                  string // Kind on claude
	}{
		{"o/none", "", "", false, true, false, true, false, "", "+none", "+sandbox", "host"},
		{"o/box", "", "box", true, true, true, true, true, "box", "box", "box", "playpen"},
		{"o/open", "box", "box", true, true, true, true, true, "box", "box", "box", "playpen"},
		{"o/box", "open", "open", false, false, false, false, true, "", "open", "open", "host"},
		{"o/box", "+none", "+none", false, false, false, false, true, "", "+none", "+none", "host"},
		{"o/none", "+sandbox", "+sandbox", true, true, true, true, true, "", "+sandbox", "+sandbox", "playpen"},
		{"o/box", "+sandbox", "+sandbox", true, true, true, true, true, "", "+sandbox", "+sandbox", "playpen"},
		{"o/none", "box", "box", true, true, true, true, true, "box", "box", "box", "playpen"},
		{"o/box", "gone", "gone", true, true, true, true, true, "gone", "gone", "gone", ""},
	} {
		p := cfg.Place(c.repo, c.claimed)
		if p.Kind("claude") != c.kind {
			t.Errorf("%s claimed in %s: of kind %q, want %q", c.repo, c.claimed, p.Kind("claude"), c.kind)
		}
		at := c.repo + " claimed in " + c.claimed
		if p.Name != c.name || p.Claim("claude") != c.claimClaude || p.Claim("keyed") != c.claimKey {
			t.Errorf("%s: %q, claims %q and %q", at, p.Name, p.Claim("claude"), p.Claim("keyed"))
		}
		if p.Boxed("claude") != c.claude || p.Boxed("keyed") != c.keyed || p.CanBox("claude") != c.canClaude || p.CanBox("keyed") != c.canKeyed {
			t.Errorf("%s: boxed %v %v, can be %v %v", at, p.Boxed("claude"), p.Boxed("keyed"), p.CanBox("claude"), p.CanBox("keyed"))
		}
		if got := cfg.ReviewEnvironment(p.Name); got != c.reviewer || p.CanReview("claude") != c.review {
			t.Errorf("%s: reviewed in %q, on claude %v", at, got, p.CanReview("claude"))
		}
	}
	for _, name := range []string{environment.BySandbox, environment.None} {
		if err := validateEnvironments(Config{Environment: map[string]Environment{name: {Kind: KindHost}}}); err == nil {
			t.Errorf("an environment can be named %s", name)
		}
	}
}

// A container environment loads, and is one that nix can be needed of, on a machine that declares the kind.
func TestContainerEnvironment(t *testing.T) {
	t.Parallel()
	body := boxes + `[environment.ship]
kind = "container"
base = "github:o/images#agent"
command = "/opt/playpen"
[machine.shirka]
rex = "shirka"
workspace_root = "/work"
capabilities = ["linux", "container"]
[machine.ash]
[projects."o/r"]
environment = "ship"
pool = ["shirka"]
isolation = ["container"]
needs = ["nix"]
`
	cfg, err := Load(Options{Home: home, Config: write(t, body)})
	if err != nil {
		t.Fatal(err)
	}
	e := cfg.Environment["ship"]
	if e.Kind != KindContainer || len(e.Missing()) != 0 || cfg.PlaypenCommand("ship") != "/opt/playpen" || !cfg.BoxableIn(KindContainer, "claude") {
		t.Errorf("%+v, missing %q", e, e.Missing())
	}
	if got := cfg.ClaimOf("o/r", KindContainer); got != "ship" {
		t.Errorf("claimed in %q", got)
	}
	if got := (Environment{Kind: KindContainer}).Missing(); !slices.Equal(got, []string{"base"}) {
		t.Errorf("with no key it lacks %q", got)
	}
	if _, err := Load(Options{Home: home, Config: write(t, strings.Replace(body, `environment = "ship"`, "", 1))}); err == nil || !strings.Contains(err.Error(), `"container" needs the project's environment`) {
		t.Errorf("accepting a container with no environment of the kind: %v", err)
	}
}

// A project names one environment of each kind, and a run isolated as a kind is claimed in that one. Each level
// replaces the one it overrides whole, and an `isolation` leaves out the environments of other kinds.
func TestEnvironmentForEachKind(t *testing.T) {
	t.Parallel()
	cfg, err := Load(Options{Home: home, Config: write(t, boxes+`[environment.ship]
kind = "container"
[projects]
environment = ["far", "ship"]
[projects."o/*"]
environment = ["box", "far"]
[projects."o/r"]
environment = ["ship", "far"]
[projects."p/r"]
isolation = ["container", "vm", "playpen"]
[projects."p/one"]
isolation = ["vm"]
[projects."p/name"]
environment = "ship"
[projects."p/unset"]
environment = ""
[projects."q/away"]
environment = ["box", "open"]
pool = ["shirka"]
stages = { review = { rounds = 2 } }
[machine.shirka]
rex = "shirka"
`)})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		repo                    string
		names, isolations       string
		playpen, vm, ship, host string // what a run isolated as each is claimed in
		first                   string // where one not claimed yet works, when nothing else decides
		placed                  bool
	}{
		{"x/y", "far ship", "vm container", "+sandbox", "far", "ship", "+none", "far", true},
		{AnyRepo, "far ship", "vm container", "+sandbox", "far", "ship", "+none", "far", true},
		{"o/other", "box far", "playpen vm", "box", "far", "+sandbox", "+none", "box", true},
		{"o/r", "ship far", "container vm", "+sandbox", "far", "ship", "+none", "ship", true},
		{"p/r", "far ship", "container vm playpen", "+sandbox", "far", "ship", "+none", "ship", true},
		{"p/one", "far", "vm", "+sandbox", "far", "+sandbox", "+none", "far", true},
		{"p/name", "ship", "container", "+sandbox", "+sandbox", "ship", "+none", "ship", false},
		{"p/unset", "far ship", "vm container", "+sandbox", "far", "ship", "+none", "far", true},
		{"q/away", "box open", "playpen host", "box", "+sandbox", "+sandbox", "open", "box", true},
	} {
		if got := strings.Join(cfg.EnvironmentsOf(c.repo), " "); got != c.names {
			t.Errorf("%s: environments %q, want %q", c.repo, got, c.names)
		}
		if got := strings.Join(cfg.Isolations(c.repo), " "); got != c.isolations {
			t.Errorf("%s: isolations %q, want %q", c.repo, got, c.isolations)
		}
		for kind, want := range map[string]string{KindPlaypen: c.playpen, KindVM: c.vm, KindContainer: c.ship, KindHost: c.host} {
			if got := cfg.ClaimOf(c.repo, kind); got != want {
				t.Errorf("%s: a run in a %s is claimed in %q, want %q", c.repo, kind, got, want)
			}
		}
		if got := cfg.Place(c.repo, "").Name; got != c.first || cfg.Placed(c.repo) != c.placed {
			t.Errorf("%s: works in %q, placed %v", c.repo, got, cfg.Placed(c.repo))
		}
	}
}
