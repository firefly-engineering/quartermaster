package config

import (
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
)

const home = "/home/u"

// write puts body in a fresh config.toml and returns its path; an empty body writes nothing.
func write(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.toml")
	if body != "" {
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return path
}

func wantDefaults() Config {
	return Config{
		Vault:    Vault{Dir: "worklog", Name: "worklog"},
		Dispatch: Dispatch{WorkspaceRoot: "/home/u/.local/share/quartermaster/worklog/workspaces"},
		Harness: map[string]Harness{
			"claude": {Kind: "claude"},
		},
		Tiers:    map[string]string{"default": "claude"},
		Projects: Projects{Root: "/home/u/src/github.com", Repos: map[string]Project{}},
	}
}

func TestLoad(t *testing.T) {
	t.Parallel()
	full := `
[vault]
repo = "~/src/github.com/sigma/worklog"
dir = "notes"
name = "wl"

[dispatch]
workspace_root = "/ws"

[harness.opus]
kind = "claude"
args = ["--model", "opus"]

[harness.kimi]
kind = "omp"
args = ["--model", "kimi"]

[harness.spare]
kind = "codex"

[tiers]
default = "opus"
research = "kimi"

[projects]
root = "~/code"

[projects."arbora-partners/trunk"]
path = "~/src/github.com/arbora-partners/trunk"
workspace = "trunk"

[projects."arbora-partners/IaC"]
path = "/abs/IaC"
workspace = "IaC"

[linear.acme]
api_key_command = ["op", "read", "op://work/linear/key"]
`
	tests := []struct {
		name        string
		defaultFile string // body of the file at the default path
		configFile  string // body of the file named by --config
		vault       string // --vault
		want        func(*Config)
	}{
		{
			name: "defaults alone when no user file exists",
			want: func(*Config) {},
		},
		{
			name:        "the user file overrides defaults and expands ~",
			defaultFile: full,
			want: func(c *Config) {
				c.Vault = Vault{Repo: "/home/u/src/github.com/sigma/worklog", Dir: "notes", Name: "wl"}
				c.Dispatch.WorkspaceRoot = "/ws"
				c.Harness = map[string]Harness{
					"opus":  {Kind: "claude", Args: []string{"--model", "opus"}},
					"kimi":  {Kind: "omp", Args: []string{"--model", "kimi"}},
					"spare": {Kind: "codex"},
				}
				c.Tiers = map[string]string{"default": "opus", "research": "kimi"}
				c.Projects = Projects{Root: "/home/u/code", Repos: map[string]Project{
					"arbora-partners/trunk": {Path: "/home/u/src/github.com/arbora-partners/trunk", Workspace: "trunk"},
					"arbora-partners/IaC":   {Path: "/abs/IaC", Workspace: "IaC"},
				}}
				c.Linear = map[string]Linear{"acme": {APIKeyCommand: []string{"op", "read", "op://work/linear/key"}}}
			},
		},
		{
			name:        "projects.root as a dotted key, beside an override of the workspace alone",
			defaultFile: "projects.root = \"/src\"\n[projects.\"o/r\"]\nworkspace = \"w\"\n",
			want: func(c *Config) {
				c.Projects = Projects{Root: "/src", Repos: map[string]Project{"o/r": {Workspace: "w"}}}
			},
		},
		{
			name: "user harness and tiers tables replace the built-in ones whole",
			defaultFile: "[harness.claude]\nkind = \"claude\"\nargs = [\"--fast\"]\n[harness.glm_5-x]\nkind = \"omp\"\n" +
				"[tiers]\ndefault = \"claude\"\nbasic-implementation = \"glm_5-x\"\n",
			want: func(c *Config) {
				c.Harness = map[string]Harness{"claude": {Kind: "claude", Args: []string{"--fast"}}, "glm_5-x": {Kind: "omp"}}
				c.Tiers = map[string]string{"default": "claude", "basic-implementation": "glm_5-x"}
			},
		},
		{
			name:        "a harness may start under a command other than its kind",
			defaultFile: "[harness.agy]\nkind = \"antigravity\"\ncommand = \"agy\"\n[tiers]\ndefault = \"agy\"\n",
			want: func(c *Config) {
				c.Harness = map[string]Harness{"agy": {Kind: "antigravity", Command: "agy"}}
				c.Tiers = map[string]string{"default": "agy"}
			},
		},
		{
			name:        "a harness without args keeps none, not the built-in ones",
			defaultFile: "[harness.claude]\nkind = \"claude\"\n[harness.glm]\nkind = \"omp\"\n",
			want: func(c *Config) {
				c.Harness = map[string]Harness{"claude": {Kind: "claude"}, "glm": {Kind: "omp"}}
			},
		},
		{
			name:        "user tables replace the built-in harness set and default tier whole",
			defaultFile: "[harness.glm]\nkind = \"omp\"\n[tiers]\ndefault = \"glm\"\n",
			want: func(c *Config) {
				c.Harness = map[string]Harness{"glm": {Kind: "omp"}}
				c.Tiers = map[string]string{"default": "glm"}
			},
		},
		{
			name:        "keys the user file omits keep their defaults",
			defaultFile: "[vault]\nrepo = \"/v\"\n",
			want:        func(c *Config) { c.Vault.Repo = "/v" },
		},
		{
			name:        "--config replaces the default path",
			defaultFile: "[vault]\nrepo = \"/from-default\"\n",
			configFile:  "[vault]\nname = \"flagged\"\n",
			want:        func(c *Config) { c.Vault.Name = "flagged" },
		},
		{
			name:        "--vault overrides the user file",
			defaultFile: "[vault]\nrepo = \"/from-file\"\n",
			vault:       "~/v",
			want:        func(c *Config) { c.Vault.Repo = "/home/u/v" },
		},
		{
			name:       "--vault overrides the --config file",
			configFile: "[vault]\nrepo = \"/from-file\"\n",
			vault:      "/flag",
			want:       func(c *Config) { c.Vault.Repo = "/flag" },
		},
		{
			name:        "a bare ~ is the home directory",
			defaultFile: "[dispatch]\nworkspace_root = \"~\"\n",
			want:        func(c *Config) { c.Dispatch.WorkspaceRoot = home },
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			opts := Options{Home: home, DefaultPath: write(t, tt.defaultFile), Vault: tt.vault}
			if tt.configFile != "" {
				opts.Config = write(t, tt.configFile)
			}
			got, err := Load(opts)
			if err != nil {
				t.Fatal(err)
			}
			want := wantDefaults()
			tt.want(&want)
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("got  %+v\nwant %+v", got, want)
			}
		})
	}
}

func TestLoadNoDefaultPath(t *testing.T) {
	t.Parallel()
	got, err := Load(Options{Home: home})
	if err != nil {
		t.Fatal(err)
	}
	if want := wantDefaults(); !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v, want %+v", got, want)
	}
}

func TestLoadErrors(t *testing.T) {
	t.Parallel()
	missing := filepath.Join(t.TempDir(), "absent.toml")
	tests := []struct {
		name   string
		file   string // body of the user file
		noHome bool
		opts   Options
		want   []string // substrings the error must contain
	}{
		{
			name: "unknown top-level key",
			file: "colour = \"red\"\n",
			want: []string{"unknown key", "colour"},
		},
		{
			name: "multiplexer, gone with the one choice it had",
			file: "multiplexer = \"rex\"\n",
			want: []string{"unknown key", "multiplexer"},
		},
		{
			name: "linear workspace with no api_key_command",
			file: "[linear.acme]\n",
			want: []string{`linear."acme".api_key_command`, "not set"},
		},
		{
			name: "linear workspace with an empty api_key_command",
			file: "[linear.acme]\napi_key_command = []\n",
			want: []string{`linear."acme".api_key_command`, "not set"},
		},
		{
			name: "linear workspace with an empty program",
			file: "[linear.acme]\napi_key_command = [\"\", \"x\"]\n",
			want: []string{`linear."acme".api_key_command`, "not set"},
		},
		{
			name: "unknown key in a linear workspace",
			file: "[linear.acme]\napi_key_command = [\"op\"]\napi_key = \"k\"\n",
			want: []string{"unknown key", "linear.acme.api_key"},
		},
		{
			name: "review command with an empty program",
			file: "[review]\ncommand = [\"\", \"x\"]\n",
			want: []string{"review.command", "program"},
		},
		{
			name: "unknown nested key",
			file: "[vault]\nrepos = \"/v\"\n",
			want: []string{"unknown key", "vault.repos"},
		},
		{
			name: "unknown key in a project",
			file: "[projects.\"o/r\"]\npath = \"/p\"\nlabel = \"x\"\n",
			want: []string{"unknown key", "label"},
		},
		{
			name: "project key without a slash",
			file: "[projects.trunk]\npath = \"/p\"\n",
			want: []string{"projects", `"trunk"`, "owner/repo"},
		},
		{
			name: "project key with an empty owner",
			file: "[projects.\"/trunk\"]\npath = \"/p\"\n",
			want: []string{`"/trunk"`, "owner/repo"},
		},
		{
			name: "project key with an empty repo",
			file: "[projects.\"o/\"]\npath = \"/p\"\n",
			want: []string{`"o/"`, "owner/repo"},
		},
		{
			name: "project key with two slashes",
			file: "[projects.\"o/r/x\"]\npath = \"/p\"\n",
			want: []string{`"o/r/x"`, "owner/repo"},
		},
		{
			name: "project key with a forbidden character",
			file: "[projects.\"o/r#1\"]\npath = \"/p\"\n",
			want: []string{`"o/r#1"`, "owner/repo"},
		},
		{
			name: "project repo of dots",
			file: "[projects.\"o/..\"]\npath = \"/p\"\n",
			want: []string{`"o/.."`, "owner/repo"},
		},
		{
			name: "malformed TOML",
			file: "[vault\n",
			want: []string{"config.toml"},
		},
		{
			name: "wrong value type",
			file: "[vault]\nrepo = 3\n",
			want: []string{"config.toml", "repo"},
		},
		{
			name: "--config names a missing file",
			opts: Options{Config: missing},
			want: []string{"absent.toml"},
		},
		{
			name:   "~ with no home directory",
			file:   "[vault]\nrepo = \"~/v\"\n[dispatch]\nworkspace_root = \"/ws\"\n",
			noHome: true,
			want:   []string{"vault.repo", "home"},
		},
		{
			name:   "default workspace_root with no home directory",
			noHome: true,
			want:   []string{"dispatch.workspace_root", "home"},
		},
		{
			name: "relative --config",
			opts: Options{Config: "config.toml"},
			want: []string{`"config.toml"`, "absolute"},
		},
		{
			name: "~user is not expanded, so is relative",
			file: "[vault]\nrepo = \"~bob/v\"\n",
			want: []string{`"~bob/v"`, "absolute"},
		},
		{
			name: "relative --vault",
			opts: Options{Vault: "."},
			want: []string{"--vault", "absolute"},
		},
		{
			name: "relative vault.repo",
			file: "[vault]\nrepo = \"v\"\n",
			want: []string{"vault.repo", "absolute"},
		},
		{
			name: "relative project path",
			file: "[projects.\"o/r\"]\npath = \"r\"\n",
			want: []string{`projects."o/r".path`, "absolute"},
		},
		{
			name:   "default projects.root with no home directory",
			file:   "[dispatch]\nworkspace_root = \"/ws\"\n",
			noHome: true,
			want:   []string{"projects.root", "home"},
		},
		{
			name: "relative projects.root",
			file: "[projects]\nroot = \"src\"\n",
			want: []string{"projects.root", "absolute"},
		},
		{
			name: "projects.root not a string",
			file: "[projects.root]\npath = \"/p\"\n",
			want: []string{"config.toml", "projects.root"},
		},
		{
			name: "a project not a table",
			file: "[projects]\n\"o/r\" = \"/p\"\n",
			want: []string{"config.toml", `projects."o/r"`},
		},
		{
			name: "unknown key in projects",
			file: "[projects]\nroots = \"/p\"\n",
			want: []string{`"roots"`, "root or owner/repo"},
		},
		{
			name: "harness.worker is gone",
			file: "[harness.worker]\nkind = \"omp\"\n",
			want: []string{"[harness.worker] is gone: name your harnesses and map tiers to them in [tiers]"},
		},
		{
			name: "tiers without default",
			file: "[tiers]\ndesign = \"claude\"\n",
			want: []string{"[tiers]", "default"},
		},
		{
			name: "a tier not in the skill's list",
			file: "[tiers]\ndefault = \"claude\"\nlane = \"glm\"\n",
			want: []string{`"lane"`, "default", "research", "basic-implementation", "security-review"},
		},
		{
			name: "a tier naming an undefined harness",
			file: "[tiers]\ndefault = \"claude\"\ndesign = \"gpt\"\n",
			want: []string{"tiers.design", `"gpt"`, "not defined"},
		},
		{
			name: "built-in tiers naming a harness the user's set dropped",
			file: "[harness.glm]\nkind = \"omp\"\n",
			want: []string{"tiers.default", `"claude"`, "not defined"},
		},
		{
			name: "a harness named as another's second agent",
			file: "[harness.claude]\nkind = \"claude\"\n[harness.claude-2]\nkind = \"claude\"\n",
			want: []string{`"claude-2"`, `"claude"`, "agent"},
		},
		{
			name: "a harness without a kind",
			file: "[harness.claude]\nkind = \"claude\"\n[harness.glm]\nargs = [\"x\"]\n",
			want: []string{"harness.glm.kind"},
		},
		{
			name: "a harness command with whitespace",
			file: "[harness.claude]\nkind = \"claude\"\ncommand = \"claude --fast\"\n",
			want: []string{"harness.claude.command", "args"},
		},
		{
			name: "a harness name starting with a digit",
			file: "[harness.1claude]\nkind = \"claude\"\n[tiers]\ndefault = \"1claude\"\n",
			want: []string{`"1claude"`, "[a-z][a-z0-9_-]*"},
		},
		{
			name: "a harness name with an upper-case letter",
			file: "[harness.Claude]\nkind = \"claude\"\n[tiers]\ndefault = \"Claude\"\n",
			want: []string{`"Claude"`, "[a-z][a-z0-9_-]*"},
		},
		{
			name: "a harness name with a dot",
			file: "[harness.\"c.l\"]\nkind = \"claude\"\n[tiers]\ndefault = \"c.l\"\n",
			want: []string{`"c.l"`, "[a-z][a-z0-9_-]*"},
		},
		{
			name: "unknown key in a harness",
			file: "[harness.claude]\nkind = \"claude\"\nmodel = \"opus\"\n",
			want: []string{"unknown key", "harness.claude.model"},
		},
		{
			name:   "--vault ~ with no home directory",
			file:   "[dispatch]\nworkspace_root = \"/ws\"\n",
			noHome: true,
			opts:   Options{Vault: "~/v"},
			want:   []string{"--vault", "home"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			opts := tt.opts
			if !tt.noHome {
				opts.Home = home
			}
			if opts.Config == "" {
				opts.DefaultPath = write(t, tt.file)
			}
			_, err := Load(opts)
			if err == nil {
				t.Fatal("no error")
			}
			for _, w := range tt.want {
				if !strings.Contains(err.Error(), w) {
					t.Errorf("error %q lacks %q", err, w)
				}
			}
		})
	}
}

func TestHarnessFor(t *testing.T) {
	t.Parallel()
	c := Config{
		Harness: map[string]Harness{"claude": {Kind: "claude"}, "glm": {Kind: "omp", Args: []string{"--model", "glm-5"}}},
		Tiers:   map[string]string{"default": "claude", "refactoring": "glm"},
	}
	for _, tc := range []struct {
		tier, want string
	}{
		{"refactoring", "glm"},
		{"design", "claude"},
		{"", "claude"},
	} {
		if name, h := c.HarnessFor(tc.tier); name != tc.want || h.Kind != c.Harness[tc.want].Kind {
			t.Errorf("%q: %q %+v, want %q", tc.tier, name, h, tc.want)
		}
	}
	if name, h := (Config{}).HarnessFor("design"); name != "" || h.Kind != "" {
		t.Errorf("no tiers: %q %+v", name, h)
	}
}

func TestProject(t *testing.T) {
	t.Parallel()
	p := Projects{Root: "/src", Repos: map[string]Project{
		"o/moved": {Path: "/elsewhere/moved"},
		"o/named": {Workspace: "nm"},
	}}
	for _, c := range []struct {
		repo string
		want Project
	}{
		{"o/r", Project{Path: "/src/o/r"}},
		{"other/thing", Project{Path: "/src/other/thing"}},
		{"o/moved", Project{Path: "/elsewhere/moved"}},
		{"o/named", Project{Path: "/src/o/named", Workspace: "nm"}},
	} {
		if got := p.Project(c.repo); got != c.want {
			t.Errorf("%s: %+v, want %+v", c.repo, got, c.want)
		}
	}
	if got := (Projects{}).Project("o/r"); got != (Project{}) {
		t.Errorf("no root: %+v, want no path", got)
	}
}

func TestHarnessPrompt(t *testing.T) {
	t.Parallel()
	omp, claude := Harness{Kind: "omp"}, Harness{Kind: "claude"}
	for _, tc := range []struct {
		h          Harness
		text, want string
	}{
		{omp, "/mass-implement acme/web #20\n\nKeep it small.", "/skill:mass-implement acme/web #20\n\nKeep it small."},
		{omp, "/implement", "/skill:implement"},
		{omp, "/skill:implement acme/web#20", "/skill:implement acme/web#20"},
		{omp, "/Users/me/notes.md says why", "/Users/me/notes.md says why"},
		{omp, "Fix the form, then /implement it", "Fix the form, then /implement it"},
		{omp, "/ alone", "/ alone"},
		{claude, "/mass-implement acme/web #20", "/mass-implement acme/web #20"},
	} {
		if got := tc.h.Prompt(tc.text); got != tc.want {
			t.Errorf("%s %q: %q, want %q", tc.h.Kind, tc.text, got, tc.want)
		}
	}
}

func TestHarnessProgram(t *testing.T) {
	t.Parallel()
	if got := (Harness{Kind: "claude"}).Program(); got != "claude" {
		t.Errorf("no command: %q, want kind", got)
	}
	if got := (Harness{Kind: "antigravity", Command: "agy"}).Program(); got != "agy" {
		t.Errorf("command: %q, want agy", got)
	}
}

func TestLoadPrivate(t *testing.T) {
	t.Parallel()
	tests := []struct{ name, file, want string }{
		{"valid", "[projects.\"o/r\"]\nprivate = { remote = \"private\" }\n", ""},
		{"valid beside a path", "[projects.\"o/r\"]\npath = \"/p\"\nprivate = { remote = \"private\" }\n", ""},
		{"origin", "[projects.\"o/r\"]\nprivate = { remote = \"origin\" }\n", `projects."o/r".private: remote "origin" is the project's public remote`},
		{"no remote", "[projects.\"o/r\"]\nprivate = {}\n", "remote is not set"},
		{"unknown key", "[projects.\"o/r\"]\nprivate = { remote = \"p\", url = \"x\" }\n", "unknown key projects.\"o/r\".private.url"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			cfg, err := Load(Options{Home: home, Config: write(t, tt.file)})
			if tt.want != "" {
				if err == nil || !strings.Contains(err.Error(), tt.want) {
					t.Fatalf("Load error = %v, want %q", err, tt.want)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if p := cfg.Projects.Repos["o/r"].Private; p == nil || p.Remote != "private" {
				t.Errorf("Private = %+v", p)
			}
		})
	}
	cfg, err := Load(Options{Home: home, Config: write(t, "[projects.\"o/r\"]\npath = \"/p\"\n")})
	if err != nil || cfg.Projects.Repos["o/r"].Private != nil {
		t.Errorf("a project with no private key has a private tracker: %v, %+v", err, cfg.Projects.Repos["o/r"])
	}
}

func TestLoadProjectLinear(t *testing.T) {
	t.Parallel()
	key := "[linear.acme]\napi_key_command = [\"k\"]\n"
	tests := []struct{ name, file, want string }{
		{"valid", key + "[projects.\"o/r\"]\nlinear = { team = \"acme/ENG\" }\n", ""},
		{"not a team", key + "[projects.\"o/r\"]\nlinear = { team = \"ENG\" }\n", `projects."o/r".linear.team: team "ENG"`},
		{"no key for the workspace", "[projects.\"o/r\"]\nlinear = { team = \"acme/ENG\" }\n", `workspace "acme" needs a [linear.acme]`},
		{"with a project", key + "[projects.\"o/r\"]\nlinear = { team = \"acme/ENG\", project = \"Checkout\" }\n", ""},
		{"empty project", key + "[projects.\"o/r\"]\nlinear = { team = \"acme/ENG\", project = \"\" }\n", `projects."o/r".linear.project is empty`},
		{"unknown key", key + "[projects.\"o/r\"]\nlinear = { team = \"acme/ENG\", x = \"x\" }\n", "unknown key"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			cfg, err := Load(Options{Home: home, Config: write(t, tt.file)})
			if tt.want != "" {
				if err == nil || !strings.Contains(err.Error(), tt.want) {
					t.Fatalf("Load error = %v, want %q", err, tt.want)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if l := cfg.Projects.Repos["o/r"].Linear; l == nil || l.Team != "acme/ENG" {
				t.Errorf("Linear = %+v", l)
			}
		})
	}
}

// Several harnesses may share a kind (ADR 0020): claude at two models, and antigravity.
func TestLoadHarnessesOfOneKind(t *testing.T) {
	t.Parallel()
	cfg, err := Load(Options{Home: home, DefaultPath: write(t, `
[harness.fast]
kind = "claude"
args = ["--model", "haiku"]
[harness.deep]
kind = "claude"
args = ["--model", "opus", "--effort", "high"]
[harness.agy]
kind = "antigravity"
command = "agy"
args = ["--model", "m", "--effort", "low"]
[tiers]
default = "fast"
design = "deep"
research = "agy"
`)})
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.HarnessesOfKind("claude"); !reflect.DeepEqual(got, []string{"deep", "fast"}) {
		t.Errorf("HarnessesOfKind(claude) = %v", got)
	}
	if name, h := cfg.HarnessFor("research"); name != "agy" || h.Program() != "agy" || h.Kind != "antigravity" {
		t.Errorf("research -> %q %+v", name, h)
	}
	if h := cfg.Harness["agy"]; h.Prompt("/implement x") != "/implement x" {
		t.Errorf("antigravity rewrites a slash command: %q", h.Prompt("/implement x"))
	}
}

// A harness's account is its kind unless it names one, and a pool is antigravity's (ADR 0020).
func TestLoadHarnessAccounts(t *testing.T) {
	t.Parallel()
	cfg, err := Load(Options{Home: home, DefaultPath: write(t, `
[harness.fast]
kind = "claude"
[harness.work]
kind = "claude"
account = "work"
[harness.agy]
kind = "antigravity"
pool = "Gemini Models"
trust_file = "~/agy/settings.json"
[harness.agy-pro]
kind = "antigravity"
trust_file = "~/agy/settings.json"
[tiers]
default = "fast"
`)})
	if err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{"fast": "claude", "work": "work", "agy": "antigravity"} {
		if got := cfg.Harness[name].AccountName(); got != want {
			t.Errorf("%s account = %q, want %q", name, got, want)
		}
	}
	if cfg.Harness["agy"].Pool != "Gemini Models" {
		t.Errorf("pool = %q", cfg.Harness["agy"].Pool)
	}
	if got, want := cfg.TrustFiles(), []string{filepath.Join(home, "agy/settings.json")}; !slices.Equal(got, want) {
		t.Errorf("trust files = %q, want %q", got, want)
	}
	for name, body := range map[string]string{
		"pool of a claude harness":       "[harness.c]\nkind = \"claude\"\npool = \"x\"\n[tiers]\ndefault = \"c\"\n",
		"trust_file of a claude harness": "[harness.c]\nkind = \"claude\"\ntrust_file = \"/x\"\n[tiers]\ndefault = \"c\"\n",
		"relative trust_file":            "[harness.c]\nkind = \"antigravity\"\ntrust_file = \"x.json\"\n[tiers]\ndefault = \"c\"\n",
		"one account of two kinds":       "[harness.c]\nkind = \"claude\"\naccount = \"a\"\n[harness.o]\nkind = \"omp\"\naccount = \"a\"\n[tiers]\ndefault = \"c\"\n",
	} {
		if _, err := Load(Options{Home: home, DefaultPath: write(t, body)}); err == nil {
			t.Errorf("%s: loaded", name)
		}
	}
}

// TestLoadReview: [review] command is the developer's argv, and no default names one.
func TestLoadReview(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "worklog.toml")
	if err := os.WriteFile(path, []byte("[review]\ncommand = [\"tuicr\", \"--no-update-check\"]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := Load(Options{Home: home, Config: path})
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"tuicr", "--no-update-check"}; !reflect.DeepEqual(got.Review.Command, want) {
		t.Fatalf("review.command = %q, want %q", got.Review.Command, want)
	}
	none, err := Load(Options{Home: home})
	if err != nil {
		t.Fatal(err)
	}
	if none.Review.Command != nil {
		t.Fatalf("a default review.command %q: a reviewer is a developer's choice", none.Review.Command)
	}
}
