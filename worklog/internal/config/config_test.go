package config

import (
	"cmp"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/firefly-engineering/quartermaster/internal/quota"
	"github.com/firefly-engineering/quartermaster/internal/tracker"
	"github.com/firefly-engineering/quartermaster/internal/vocab"
	"github.com/firefly-engineering/quartermaster/skills"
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
		Vault: Vault{Dir: "worklog", Name: "worklog"},
		Dispatch: Dispatch{
			WorkspaceRoot:           "/home/u/.local/share/quartermaster/worklog/workspaces",
			UnattendedLabelPrefix:   DefaultUnattendedLabelPrefix,
			UnattendedLabelPrefixes: map[Role]string{RoleRework: "♻️", RoleReview: "🔍", RoleRespond: "💬", RoleTriage: "🏷️"},
			NeedsLabelPrefix:        "needs:",
		},
		Harness: map[string]Harness{
			"claude": {Kind: "claude"},
		},
		Models:      []Model{{Name: "default", Channels: []Channel{{Harness: "claude"}}}},
		TierMinimum: map[string]string{"default": "default"},
		Quota:       Quota{Grace: quota.DefaultGrace},
		Projects:    Projects{Root: "/home/u/src/github.com", Repos: map[string]Project{}},
		Playpen:     Playpen{Command: "playpen"},
		Publish:     Publish{Mentions: []string{"me"}, ConflictRounds: new(2)},
		Refresh:     Refresh{KeptTabAfter: Duration(DefaultKeptTabAfter), BlockedAfter: Duration(DefaultBlockedAfter), HeldAfter: Duration(DefaultHeldAfter)},
		Stages:      StageSettings{OptOutLabel: "no-stages"},
		Prepare:     Prepare{Auto: true, KeepUnused: Duration(24 * time.Hour)},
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

[[model]]
name = "kimi-k"
channels = [{ harness = "kimi" }]

[[model]]
name = "opus-high"
channels = [
  { harness = "opus", args = ["--effort", "high"] },
  { harness = "spare" },
]

[tier_minimum]
default = "opus-high"
research = "kimi-k"

[quota]
pace_margin = 0.05
grace = 0.1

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
				c.Models = []Model{
					{Name: "kimi-k", Channels: []Channel{{Harness: "kimi"}}},
					{Name: "opus-high", Channels: []Channel{{Harness: "opus", Args: []string{"--effort", "high"}}, {Harness: "spare"}}},
				}
				c.TierMinimum = map[string]string{"default": "opus-high", "research": "kimi-k"}
				c.Quota.PaceMargin = 0.05
				c.Quota.Grace = 0.1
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
			name: "user harness, model and tier_minimum tables replace the built-in ones whole",
			defaultFile: "[harness.claude]\nkind = \"claude\"\nargs = [\"--fast\"]\n[harness.glm_5-x]\nkind = \"omp\"\n" +
				"[[model]]\nname = \"glm\"\nchannels = [{ harness = \"glm_5-x\" }]\n" +
				"[[model]]\nname = \"opus\"\nchannels = [{ harness = \"claude\" }]\n" +
				"[tier_minimum]\ndefault = \"opus\"\nbasic-implementation = \"glm\"\n",
			want: func(c *Config) {
				c.Harness = map[string]Harness{"claude": {Kind: "claude", Args: []string{"--fast"}}, "glm_5-x": {Kind: "omp"}}
				c.Models = []Model{
					{Name: "glm", Channels: []Channel{{Harness: "glm_5-x"}}},
					{Name: "opus", Channels: []Channel{{Harness: "claude"}}},
				}
				c.TierMinimum = map[string]string{"default": "opus", "basic-implementation": "glm"}
			},
		},
		{
			name:        "a harness may start under a command other than its kind",
			defaultFile: "[harness.agy]\nkind = \"antigravity\"\ncommand = \"agy\"\n[[model]]\nname = \"g\"\nchannels = [{ harness = \"agy\", pool = \"Gemini Models\" }]\n[tier_minimum]\ndefault = \"g\"\n",
			want: func(c *Config) {
				c.Harness = map[string]Harness{"agy": {Kind: "antigravity", Command: "agy"}}
				c.Models = []Model{{Name: "g", Channels: []Channel{{Harness: "agy", Pool: "Gemini Models"}}}}
				c.TierMinimum = map[string]string{"default": "g"}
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
			name:        "user tables replace the built-in harness set and default model whole",
			defaultFile: "[harness.glm]\nkind = \"omp\"\n[[model]]\nname = \"glm\"\nchannels = [{ harness = \"glm\" }]\n[tier_minimum]\ndefault = \"glm\"\n",
			want: func(c *Config) {
				c.Harness = map[string]Harness{"glm": {Kind: "omp"}}
				c.Models = []Model{{Name: "glm", Channels: []Channel{{Harness: "glm"}}}}
				c.TierMinimum = map[string]string{"default": "glm"}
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
			name:        "an empty publish mentions allows none",
			defaultFile: "[publish]\nmentions = []\n",
			want:        func(c *Config) { c.Publish.Mentions = []string{} },
		},
		{
			name:        "a key of prepare leaves the others at their defaults",
			defaultFile: "[prepare]\nkeep_unused = \"1h\"\n",
			want:        func(c *Config) { c.Prepare.KeepUnused = Duration(time.Hour) },
		},
		{
			name:        "prepare off",
			defaultFile: "[prepare]\nauto = false\nkeep_unused = \"1h\"\n",
			want:        func(c *Config) { c.Prepare.Auto, c.Prepare.KeepUnused = false, Duration(time.Hour) },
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
			want.File = cmp.Or(opts.Config, opts.DefaultPath)
			want.Flags.Config = opts.Config
			if opts.Vault != "" {
				want.Flags.Vault = want.Vault.Repo
			}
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
			name: "a floor of free disk space, which there is none of",
			file: "[prepare]\nmin_free_gb = 50\n",
			want: []string{"unknown key", "min_free_gb"},
		},
		{
			name: "an image kept for no time",
			file: "[prepare]\nkeep_unused = \"0s\"\n",
			want: []string{"must be positive"},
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
			name: "publish deny glob",
			file: "[publish]\ndeny = [\"[\"]\n",
			want: []string{"publish.deny", "syntax error"},
		},
		{
			name: "publish format on the config",
			file: "[publish]\nformat = [\"nix\"]\n",
			want: []string{"publish.format", "a project's"},
		},
		{
			name: "publish coauthor not a bare address",
			file: "[publish]\ncoauthors = [\"Pal <pal@example.com>\"]\n",
			want: []string{"publish.coauthors", "Pal <pal@example.com>", "an address"},
		},
		{
			name: "publish mention not a login",
			file: "[publish]\nmentions = [\"@alice\"]\n",
			want: []string{"publish.mentions", "@alice", "GitHub login"},
		},
		{
			name: "publish review on the config",
			file: "[publish]\nreview = true\n",
			want: []string{"publish.review", "a project's"},
		},
		{
			name: "project publish review with no sandboxed harness",
			file: "[projects.\"o/r\"]\npublish = { review = true }\n",
			want: []string{`projects."o/r".publish.review`, "quality-review", "sandbox"},
		},
		{
			name: "project publish negative limit",
			file: "[projects.\"o/r\"]\npublish = { max_lines = -1 }\n",
			want: []string{`projects."o/r".publish`, "max_files and max_lines"},
		},
		{
			name: "project publish negative conflict rounds",
			file: "[projects.\"o/r\"]\npublish = { conflict_rounds = -1 }\n",
			want: []string{`projects."o/r".publish.conflict_rounds`, "0 (none is sent back) or more"},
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
			want: []string{`"roots"`, "root, owner/repo or <owner>/*"},
		},
		{
			name: "wildcard with star as owner",
			file: "[projects.\"*/repo\"]\naccounts = [\"claude\"]\n",
			want: []string{`"*/repo"`, "root, owner/repo or <owner>/*"},
		},
		{
			name: "wildcard with partial repo glob",
			file: "[projects.\"o/x*\"]\naccounts = [\"claude\"]\n",
			want: []string{`"o/x*"`, "root, owner/repo or <owner>/*"},
		},
		{
			name: "harness.worker is gone",
			file: "[harness.worker]\nkind = \"omp\"\n",
			want: []string{"[harness.worker] is gone", "[[model]]", "[tier_minimum]"},
		},
		{
			name: "[tiers] is gone",
			file: "[tiers]\ndefault = \"claude\"\n",
			want: []string{"config.toml", "[tiers] is gone", "[[model]]", "[tier_minimum]"},
		},
		{
			name: "a harness pool is gone",
			file: "[harness.agy]\nkind = \"antigravity\"\npool = \"Gemini Models\"\n",
			want: []string{"harness.agy.pool is gone", "channel", "pool"},
		},
		{
			name: "tier_minimum without default",
			file: "[tier_minimum]\ndesign = \"default\"\n",
			want: []string{"[tier_minimum]", "default"},
		},
		{
			name: "a tier not in the skill's list",
			file: "[tier_minimum]\ndefault = \"default\"\nlane = \"default\"\n",
			want: []string{`"lane"`, "default", "research", "basic-implementation", "security-review"},
		},
		{
			name: "a minimum naming an unknown model",
			file: "[tier_minimum]\ndefault = \"default\"\ndesign = \"gpt\"\n",
			want: []string{"tier_minimum.design", `"gpt"`, "not defined"},
		},
		{
			name: "models given but no tier_minimum: the built-in one names a model that is gone",
			file: "[[model]]\nname = \"opus\"\nchannels = [{ harness = \"claude\" }]\n",
			want: []string{"tier_minimum.default", `"default"`, "not defined"},
		},
		{
			name: "a channel on an unknown harness",
			file: "[[model]]\nname = \"default\"\nchannels = [{ harness = \"gpt\" }]\n",
			want: []string{`model "default"`, "channels[0]", `"gpt"`, "not defined"},
		},
		{
			name: "a pool on a claude channel",
			file: "[[model]]\nname = \"default\"\nchannels = [{ harness = \"claude\", pool = \"x\" }]\n",
			want: []string{"pool is for an antigravity harness", `"claude"`},
		},
		{
			name: "a model with no channels",
			file: "[[model]]\nname = \"default\"\n",
			want: []string{`model "default"`, "no channels"},
		},
		{
			name: "a model used twice",
			file: "[[model]]\nname = \"default\"\nchannels = [{ harness = \"claude\" }]\n[[model]]\nname = \"default\"\nchannels = [{ harness = \"claude\" }]\n",
			want: []string{`"default"`, "used twice"},
		},
		{
			name: "a model name that is no slug",
			file: "[[model]]\nname = \"Opus 5\"\nchannels = [{ harness = \"claude\" }]\n",
			want: []string{`"Opus 5"`, "[a-z][a-z0-9_-]*"},
		},
		{
			name: "a model name that reads as an agent's counter",
			file: "[[model]]\nname = \"opus-2\"\nchannels = [{ harness = \"claude\" }]\n",
			want: []string{`"opus-2"`, "counter"},
		},
		{
			name: "a harness and a model that name one agent as another pair does",
			file: "[harness.a]\nkind = \"claude\"\n[harness.a-b]\nkind = \"claude\"\n" +
				"[[model]]\nname = \"b-c\"\nchannels = [{ harness = \"a\" }]\n" +
				"[[model]]\nname = \"c\"\nchannels = [{ harness = \"a-b\" }]\n" +
				"[tier_minimum]\ndefault = \"c\"\n",
			want: []string{"name an agent", `"a-b-c"`},
		},
		{
			name: "a pace margin outside 0 to 1",
			file: "[quota]\npace_margin = 2\n",
			want: []string{"quota.pace_margin", "fraction"},
		},
		{
			name: "a grace outside 0 to 1",
			file: "[quota]\ngrace = -0.5\n",
			want: []string{"quota.grace", "fraction"},
		},
		{
			name: "a grace that is not a number",
			file: "[quota]\ngrace = nan\n",
			want: []string{"quota.grace", "fraction"},
		},
		{
			name: "built-in model naming a harness the user's set dropped",
			file: "[harness.glm]\nkind = \"omp\"\n",
			want: []string{`model "default"`, `"claude"`, "not defined"},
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
			file: "[harness.1claude]\nkind = \"claude\"\n[[model]]\nname = \"x\"\nchannels = [{ harness = \"1claude\" }]\n[tier_minimum]\ndefault = \"x\"\n",
			want: []string{`"1claude"`, "[a-z][a-z0-9_-]*"},
		},
		{
			name: "a harness name with an upper-case letter",
			file: "[harness.Claude]\nkind = \"claude\"\n[[model]]\nname = \"x\"\nchannels = [{ harness = \"Claude\" }]\n[tier_minimum]\ndefault = \"x\"\n",
			want: []string{`"Claude"`, "[a-z][a-z0-9_-]*"},
		},
		{
			name: "a harness name with a dot",
			file: "[harness.\"c.l\"]\nkind = \"claude\"\n[[model]]\nname = \"x\"\nchannels = [{ harness = \"c.l\" }]\n[tier_minimum]\ndefault = \"x\"\n",
			want: []string{`"c.l"`, "[a-z][a-z0-9_-]*"},
		},
		{
			name: "unknown key in a harness",
			file: "[harness.claude]\nkind = \"claude\"\nmodel = \"opus\"\n",
			want: []string{"unknown key", "harness.claude.model"},
		},
		{
			name: "a sandbox on a harness not of kind claude",
			file: "[harness.claude]\nkind = \"claude\"\n[harness.glm]\nkind = \"omp\"\nsandbox = \"playpen\"\n",
			want: []string{"harness.glm.sandbox", `"omp"`},
		},
		{
			name: "sandbox_toolchain on an unsandboxed harness",
			file: "[harness.agy]\nkind = \"antigravity\"\nsandbox_toolchain = [\"/opt/agy\"]\n",
			want: []string{"harness.agy.sandbox_toolchain", "set sandbox"},
		},
		{
			name: "sandbox_args on an unsandboxed harness",
			file: "[harness.claude]\nkind = \"claude\"\nsandbox_args = [\"--dangerously-skip-permissions\"]\n",
			want: []string{"harness.claude.sandbox_args", "set sandbox"},
		},
		{
			name: "sandbox_command on an unsandboxed harness",
			file: "[harness.claude]\nkind = \"claude\"\nsandbox_command = \"/opt/claude\"\n",
			want: []string{"harness.claude.sandbox_command", "set sandbox"},
		},
		{
			name: "sandbox_command of two words",
			file: "[harness.claude]\nkind = \"claude\"\nsandbox = \"playpen\"\nsandbox_command = \"claude -p\"\n",
			want: []string{"harness.claude.sandbox_command", "one word"},
		},
		{
			name: "a relative sandbox_toolchain",
			file: "[harness.claude]\nkind = \"claude\"\n[harness.agy]\nkind = \"antigravity\"\nsandbox = \"playpen\"\nsandbox_toolchain = [\"opt/agy\"]\n[account.antigravity]\nmodel_minter = [\"mint\"]\ngithub_minter = [\"mint\"]\n",
			want: []string{"harness.agy.sandbox_toolchain", `"opt/agy" is not an absolute path`},
		},
		{
			name: "a sandboxed antigravity harness whose account has no GitHub minter",
			file: "[harness.claude]\nkind = \"claude\"\n[harness.agy]\nkind = \"antigravity\"\nsandbox = \"playpen\"\n[account.antigravity]\nmodel_minter = [\"mint\"]\n",
			want: []string{"harness.agy.sandbox", `account."antigravity".github_minter`},
		},
		{
			name: "a sandboxed antigravity harness whose account has no model minter",
			file: "[harness.claude]\nkind = \"claude\"\n[harness.agy]\nkind = \"antigravity\"\nsandbox = \"playpen\"\n[account.antigravity]\ngithub_minter = [\"mint\"]\n",
			want: []string{"harness.agy.sandbox", `account."antigravity".model_minter`},
		},
		{
			name: "a sandbox other than playpen",
			file: "[harness.claude]\nkind = \"claude\"\nsandbox = \"docker\"\n",
			want: []string{"harness.claude.sandbox", `"docker"`},
		},
		{
			name: "a sandboxed harness whose account has no minters",
			file: "[harness.claude]\nkind = \"claude\"\nsandbox = \"playpen\"\n",
			want: []string{"harness.claude.sandbox", `account."claude".model_minter`},
		},
		{
			name: "a sandboxed harness whose account has no GitHub minter",
			file: "[harness.claude]\nkind = \"claude\"\nsandbox = \"playpen\"\n[account.claude]\nmodel_minter = [\"mint\"]\n",
			want: []string{"harness.claude.sandbox", `account."claude".github_minter`},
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

func TestMinimumFor(t *testing.T) {
	t.Parallel()
	c := Config{TierMinimum: map[string]string{"default": "opus", "refactoring": "glm"}}
	for _, tc := range []struct {
		tier, want string
	}{
		{"refactoring", "glm"},
		{"design", "opus"},
		{"", "opus"},
	} {
		if got := c.MinimumFor(tc.tier); got != tc.want {
			t.Errorf("%q: %q, want %q", tc.tier, got, tc.want)
		}
	}
	if got := (Config{}).MinimumFor("design"); got != "" {
		t.Errorf("no tier_minimum: %q", got)
	}
}

func TestChannel(t *testing.T) {
	t.Parallel()
	h := Harness{Kind: "antigravity", Account: "work", Args: []string{"--yolo"}, SandboxArgs: []string{"--boxed"}}
	ch := Channel{Harness: "agy", Args: []string{"--model", "m"}, Pool: "Gemini Models"}
	if got, want := ch.Argv(h), []string{"--yolo", "--model", "m"}; !slices.Equal(got, want) {
		t.Errorf("Argv = %q, want %q", got, want)
	}
	if got, want := ch.SandboxArgv(h), []string{"--yolo", "--boxed", "--model", "m"}; !slices.Equal(got, want) {
		t.Errorf("SandboxArgv = %q, want %q", got, want)
	}
	if h.Args[0] != "--yolo" || len(h.Args) != 1 || h.SandboxArgs[0] != "--boxed" || len(h.SandboxArgs) != 1 {
		t.Errorf("Argv changed the harness's args: %q / %q", h.Args, h.SandboxArgs)
	}
	plain := Harness{Kind: "claude", Args: []string{"--verbose"}}
	if got, want := ch.SandboxArgv(plain), ch.Argv(plain); !slices.Equal(got, want) {
		t.Errorf("SandboxArgv without sandbox_args = %q, want %q", got, want)
	}
	if got := (Channel{}).SandboxArgv(Harness{}); got != nil {
		t.Errorf("empty SandboxArgv = %#v, want nil", got)
	}
	if got, want := ch.Quota(h), (quota.Quota{Account: "work", Pool: "Gemini Models"}); got != want {
		t.Errorf("Quota = %+v, want %+v", got, want)
	}
	if got, want := ch.Account(h), (quota.Account{Name: "work", Kind: "antigravity", Pool: "Gemini Models"}); got != want {
		t.Errorf("Account = %+v, want %+v", got, want)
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
		if got := p.Project(c.repo); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: %+v, want %+v", c.repo, got, c.want)
		}
	}
	if got := (Projects{}).Project("o/r"); !reflect.DeepEqual(got, Project{}) {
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

func TestHarnessSandboxProgram(t *testing.T) {
	t.Parallel()
	h := Harness{Kind: "claude", Command: "wrapped"}
	if got := h.SandboxProgram(); got != "wrapped" {
		t.Errorf("no sandbox_command: %q, want command", got)
	}
	h.SandboxCommand = "/opt/claude"
	if got, want := [2]string{h.SandboxProgram(), h.Program()}, [2]string{"/opt/claude", "wrapped"}; got != want {
		t.Errorf("sandboxed and unsandboxed programs = %q, want %q", got, want)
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
[[model]]
name = "haiku"
channels = [{ harness = "fast" }]
[[model]]
name = "opus-high"
channels = [{ harness = "deep" }, { harness = "agy", args = ["--model", "claude-opus-5-5-high"], pool = "Claude and GPT models" }]
[tier_minimum]
default = "haiku"
design = "opus-high"
`)})
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.HarnessesOfKind("claude"); !reflect.DeepEqual(got, []string{"deep", "fast"}) {
		t.Errorf("HarnessesOfKind(claude) = %v", got)
	}
	m, ok := cfg.Model(cfg.MinimumFor("design"))
	if h := cfg.Harness[m.Channels[1].Harness]; !ok || h.Program() != "agy" || h.Kind != "antigravity" {
		t.Errorf("design -> %+v %+v", m, h)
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
trust_file = "~/agy/settings.json"
[harness.agy-pro]
kind = "antigravity"
trust_file = "~/agy/settings.json"
[[model]]
name = "default"
channels = [{ harness = "fast" }]
`)})
	if err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{"fast": "claude", "work": "work", "agy": "antigravity"} {
		if got := cfg.Harness[name].AccountName(); got != want {
			t.Errorf("%s account = %q, want %q", name, got, want)
		}
	}
	if got, want := cfg.TrustFiles(), []string{filepath.Join(home, "agy/settings.json")}; !slices.Equal(got, want) {
		t.Errorf("trust files = %q, want %q", got, want)
	}
	for name, body := range map[string]string{
		"trust_file of a claude harness": "[harness.claude]\nkind = \"claude\"\ntrust_file = \"/x\"\n",
		"relative trust_file":            "[harness.claude]\nkind = \"antigravity\"\ntrust_file = \"x.json\"\n",
		"one account of two kinds":       "[harness.claude]\nkind = \"claude\"\naccount = \"a\"\n[harness.o]\nkind = \"omp\"\naccount = \"a\"\n",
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

// A project's publish table adds its deny globs to the floor and [publish]'s, and overrides the
// limits it sets; the floor cannot be removed.
func TestLoadPublish(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "worklog.toml")
	file := "[publish]\ndeny = [\"**/*.pem\"]\nmax_files = 10\nmax_lines = 500\nconflict_rounds = 3\ncoauthors = [\"pal@example.com\"]\nmentions = [\"me\", \"pal\"]\n\n" +
		"[projects.\"o/r\"]\npublish = { deny = [\"nix/**\"], max_lines = 50, conflict_rounds = 0, format = [\"nix\", \"run\", \"{trunk}#formatter\"], coauthors = [\"bud@example.com\"], mentions = [\"bud\"] }\n"
	if err := os.WriteFile(path, []byte(file), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(Options{Home: home, Config: path})
	if err != nil {
		t.Fatal(err)
	}
	want := Publish{Deny: []string{".github/workflows/**", "**/*.pem", "nix/**"}, MaxFiles: 10, MaxLines: 50,
		Format: []string{"nix", "run", "{trunk}#formatter"}, Coauthors: []string{"pal@example.com", "bud@example.com"},
		Mentions: []string{"me", "pal", "bud"}, ConflictRounds: new(0)}
	if got := cfg.PublishFor("o/r"); !reflect.DeepEqual(got, want) {
		t.Errorf("o/r: %+v, want %+v", got, want)
	}
	if got := cfg.PublishFor("o/other"); !reflect.DeepEqual(got, Publish{Deny: []string{".github/workflows/**", "**/*.pem"}, MaxFiles: 10, MaxLines: 500,
		Coauthors: []string{"pal@example.com"}, Mentions: []string{"me", "pal"}, ConflictRounds: new(3)}) {
		t.Errorf("o/other: %+v", got)
	}
	if got := Defaults().PublishFor("o/r"); !reflect.DeepEqual(got, Publish{Deny: PublishDenyFloor, Mentions: []string{"me"}, ConflictRounds: new(2)}) {
		t.Errorf("defaults: %+v", got)
	}
}

func TestLoadPerimetersAndOwnerTables(t *testing.T) {
	t.Parallel()
	const base = `
[harness.claude]
kind = "claude"

[harness.agy]
kind = "antigravity"
command = "agy"

[harness.claude-work]
kind = "claude"
account = "work"

[account.work]
reserved = true

[[model]]
name = "gemini-carbon"
channels = [{ harness = "agy", pool = "Gemini Models" }]

[[model]]
name = "opus-high"
channels = [
  { harness = "claude" },
  { harness = "claude-work" },
]

[tier_minimum]
default = "opus-high"
basic-implementation = "gemini-carbon"

[linear.acme]
api_key_command = ["op", "read", "key"]

[projects."arbora-partners/*"]
workspace = "arbora"
accounts = ["work"]
linear = { team = "acme/ENG" }

[projects."arbora-partners/trunk"]
path = "~/work/trunk"

[projects."arbora-partners/oss"]
workspace = "oss"
accounts = ["claude", "antigravity"]
`
	cfg, err := Load(Options{Home: home, Config: write(t, base)})
	if err != nil {
		t.Fatal(err)
	}
	// DefaultAccounts excludes reserved "work".
	if got, want := cfg.DefaultAccounts(), []string{"antigravity", "claude"}; !slices.Equal(got, want) {
		t.Errorf("DefaultAccounts = %q, want %q", got, want)
	}
	// An unconfigured repo inherits the default non-reserved accounts.
	if got, want := cfg.AccountsFor("me/app"), []string{"antigravity", "claude"}; !slices.Equal(got, want) {
		t.Errorf("AccountsFor(me/app) = %q, want %q", got, want)
	}
	// A repo under the owner wildcard inherits workspace, accounts and linear from it.
	if got := cfg.Projects.Project("arbora-partners/api"); got.Workspace != "arbora" ||
		got.Path != "/home/u/src/github.com/arbora-partners/api" ||
		got.Linear == nil || got.Linear.Team != "acme/ENG" ||
		!slices.Equal(cfg.AccountsFor("arbora-partners/api"), []string{"work"}) {
		t.Errorf("Project(arbora-partners/api) = %+v, accounts %q", got, cfg.AccountsFor("arbora-partners/api"))
	}
	// Case-insensitive lookup matches both the owner wildcard and explicit repo overrides.
	if got, want := cfg.AccountsFor("Arbora-Partners/api"), []string{"work"}; !slices.Equal(got, want) {
		t.Errorf("AccountsFor(Arbora-Partners/api) = %q, want %q", got, want)
	}
	if got, want := cfg.AccountsFor("Arbora-Partners/OSS"), []string{"antigravity", "claude"}; !slices.Equal(got, want) {
		t.Errorf("AccountsFor(Arbora-Partners/OSS) = %q, want %q", got, want)
	}
	// An explicit repo overrides the owner wildcard key by key: path overrides, workspace/accounts/linear inherit.
	if got := cfg.Projects.Project("arbora-partners/trunk"); got.Path != "/home/u/work/trunk" ||
		got.Workspace != "arbora" || got.Linear == nil || got.Linear.Team != "acme/ENG" ||
		!slices.Equal(cfg.AccountsFor("arbora-partners/trunk"), []string{"work"}) {
		t.Errorf("Project(arbora-partners/trunk) = %+v, accounts %q", got, cfg.AccountsFor("arbora-partners/trunk"))
	}
	// An explicit repo overrides workspace and accounts while still inheriting linear.
	if got := cfg.Projects.Project("arbora-partners/oss"); got.Workspace != "oss" ||
		got.Linear == nil || got.Linear.Team != "acme/ENG" ||
		!slices.Equal(cfg.AccountsFor("arbora-partners/oss"), []string{"antigravity", "claude"}) {
		t.Errorf("Project(arbora-partners/oss) = %+v, accounts %q", got, cfg.AccountsFor("arbora-partners/oss"))
	}
}

func TestLoadPerimeterErrors(t *testing.T) {
	t.Parallel()
	const harnessesAndModels = `
[harness.claude]
kind = "claude"

[harness.agy]
kind = "antigravity"
command = "agy"

[harness.claude-work]
kind = "claude"
account = "work"

[[model]]
name = "gemini-carbon"
channels = [{ harness = "agy", pool = "Gemini Models" }]

[[model]]
name = "opus-high"
channels = [
  { harness = "claude" },
  { harness = "claude-work" },
]

[tier_minimum]
default = "gemini-carbon"
design = "opus-high"
`
	tests := []struct {
		name string
		file string
		want []string
	}{
		{
			name: "unknown account in [account.*]",
			file: harnessesAndModels + "[account.ghost]\nreserved = true\n",
			want: []string{`account."ghost"`, "no harness draws on account", `"ghost"`},
		},
		{
			name: "unknown key in [account.*]",
			file: harnessesAndModels + "[account.work]\nreserved = true\nextra = 1\n",
			want: []string{"unknown key", "account.work.extra"},
		},
		{
			name: "unknown account in project accounts",
			file: harnessesAndModels + "[projects.\"o/r\"]\naccounts = [\"ghost\"]\n",
			want: []string{`projects."o/r".accounts`, "no harness draws on account", `"ghost"`},
		},
		{
			name: "unknown account in owner wildcard accounts",
			file: harnessesAndModels + "[projects.\"o/*\"]\naccounts = [\"ghost\"]\n",
			want: []string{`projects."o/*".accounts`, "no harness draws on account", `"ghost"`},
		},
		{
			name: "project perimeter leaves a tier with no channel",
			file: harnessesAndModels + "[projects.\"o/r\"]\naccounts = [\"antigravity\"]\n",
			want: []string{`projects."o/r"`, `"design"`, `"opus-high"`},
		},
		{
			name: "owner wildcard perimeter leaves a tier with no channel",
			file: harnessesAndModels + "[projects.\"o/*\"]\naccounts = [\"antigravity\"]\n",
			want: []string{`projects."o/*"`, `"design"`, `"opus-high"`},
		},
		{
			name: "project empty accounts list leaves default tier uncovered",
			file: harnessesAndModels + "[projects.\"o/r\"]\naccounts = []\n",
			want: []string{`projects."o/r"`, `"default"`},
		},
		{
			name: "project empty accounts overrides a valid owner wildcard and fails",
			file: harnessesAndModels + "[projects.\"o/*\"]\naccounts = [\"work\"]\n[projects.\"o/r\"]\naccounts = []\n",
			want: []string{`projects."o/r"`, `"default"`},
		},
		{
			name: "reserving every account serving a tier leaves default perimeter with a gap",
			file: harnessesAndModels + "[account.claude]\nreserved = true\n[account.work]\nreserved = true\n",
			want: []string{"default perimeter", `"design"`, `"opus-high"`},
		},
		{
			name: "reserving all accounts leaves default perimeter empty",
			file: "[account.claude]\nreserved = true\n",
			want: []string{"default perimeter", `"default"`},
		},
		{
			name: "bad linear in owner wildcard",
			file: harnessesAndModels + "[projects.\"o/*\"]\nlinear = { team = \"ENG\" }\n",
			want: []string{`projects."o/*".linear.team`},
		},
		{
			name: "bad private in owner wildcard",
			file: harnessesAndModels + "[projects.\"o/*\"]\nprivate = { remote = \"origin\" }\n",
			want: []string{`projects."o/*".private`, "origin"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			_, err := Load(Options{Home: home, Config: write(t, tt.file)})
			if err == nil {
				t.Fatal("loaded with no error")
			}
			for _, w := range tt.want {
				if !strings.Contains(err.Error(), w) {
					t.Errorf("error %q lacks %q", err, w)
				}
			}
		})
	}
}

func TestLoadAccountUsageCommand(t *testing.T) {
	t.Parallel()
	const base = `
[harness.claude]
kind = "claude"

[harness.claude-work]
kind = "claude"
account = "work"

[harness.agy]
kind = "antigravity"
command = "agy"

[harness.omp]
kind = "omp"

[[model]]
name = "default"
channels = [
  { harness = "claude" },
  { harness = "claude-work" },
  { harness = "agy", pool = "Gemini Models" },
  { harness = "omp" },
]

[tier_minimum]
default = "default"
`
	cfg, err := Load(Options{Home: home, Config: write(t, base+`
[account.claude]
usage_command = ["claude-usage"]

[account.work]
reserved = true
usage_command = ["claude-usage", "--account", "work"]
`)})
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got, want := cfg.Account["claude"].UsageCommand, []string{"claude-usage"}; !slices.Equal(got, want) {
		t.Errorf("claude usage_command = %q, want %q", got, want)
	}
	if got, want := cfg.Account["work"].UsageCommand, []string{"claude-usage", "--account", "work"}; !slices.Equal(got, want) {
		t.Errorf("work usage_command = %q, want %q", got, want)
	}
	if cfg.Account["antigravity"].UsageCommand != nil {
		t.Errorf("antigravity usage_command = %q, want nil", cfg.Account["antigravity"].UsageCommand)
	}

	for _, tt := range []struct {
		name string
		more string
		want []string
	}{
		{
			name: "antigravity account refused",
			more: "[account.antigravity]\nusage_command = [\"fetch\"]\n",
			want: []string{"usage_command", "antigravity", "claude"},
		},
		{
			name: "omp account refused",
			more: "[account.omp]\nusage_command = [\"fetch\"]\n",
			want: []string{"usage_command", "omp", "claude"},
		},
		{
			name: "empty usage_command refused",
			more: "[account.claude]\nusage_command = []\n",
			want: []string{"usage_command"},
		},
		{
			name: "empty program refused",
			more: "[account.claude]\nusage_command = [\"\", \"--flag\"]\n",
			want: []string{"usage_command"},
		},
		{
			name: "both commands refused",
			more: "[account.claude]\nusage_command = [\"a\"]\ntoken_command = [\"b\"]\n",
			want: []string{"usage_command", "token_command", "claude"},
		},
		{
			name: "token_command on an antigravity account refused",
			more: "[account.antigravity]\ntoken_command = [\"fetch\"]\n",
			want: []string{"token_command", "antigravity", "claude"},
		},
		{
			name: "empty token_command refused",
			more: "[account.claude]\ntoken_command = []\n",
			want: []string{"token_command"},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			_, err := Load(Options{Home: home, Config: write(t, base+tt.more)})
			if err == nil {
				t.Fatal("loaded with no error")
			}
			for _, w := range tt.want {
				if !strings.Contains(err.Error(), w) {
					t.Errorf("error %q lacks %q", err, w)
				}
			}
		})
	}
}

// A claude harness opts into playpen with its account's two minters, and playpen.command
// defaults to the name looked up on PATH (ADR 0025).
func TestSandbox(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	cfg, err := Load(Options{Home: home, DefaultPath: write(t, "[harness.claude]\nkind = \"claude\"\nsandbox = \"playpen\"\n"+
		"sandbox_args = [\"--dangerously-skip-permissions\"]\n"+
		"[account.claude]\nmodel_minter = [\"mint\", \"model\"]\ngithub_minter = [\"mint\", \"gh\"]\n")})
	if err != nil {
		t.Fatal(err)
	}
	if h := cfg.Harness["claude"]; h.Sandbox != SandboxPlaypen || cfg.Playpen.Command != "playpen" ||
		!slices.Equal(h.SandboxArgs, []string{"--dangerously-skip-permissions"}) {
		t.Errorf("harness %+v, playpen %+v", h, cfg.Playpen)
	}
	if a := cfg.Account["claude"]; !slices.Equal(a.ModelMinter, []string{"mint", "model"}) || !slices.Equal(a.GitHubMinter, []string{"mint", "gh"}) {
		t.Errorf("account %+v", a)
	}
	// An antigravity harness opts in with both minters, as a claude one, and extra toolchain roots.
	cfg, err = Load(Options{Home: home, DefaultPath: write(t, "[harness.claude]\nkind = \"claude\"\n[harness.agy]\nkind = \"antigravity\"\nsandbox = \"playpen\"\n"+
		"sandbox_toolchain = [\"~/agy/bin\", \"/opt/agy\"]\n[account.antigravity]\nmodel_minter = [\"playpen-minter-agy\"]\ngithub_minter = [\"mint\", \"gh\"]\n")})
	if err != nil {
		t.Fatal(err)
	}
	if got, want := cfg.Harness["agy"].SandboxToolchain, []string{filepath.Join(home, "agy", "bin"), "/opt/agy"}; !slices.Equal(got, want) {
		t.Errorf("sandbox_toolchain %q, want %q", got, want)
	}
	cfg, err = Load(Options{Home: home, DefaultPath: write(t, "[playpen]\ncommand = \"~/bin/playpen\"\n")})
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(home, "bin", "playpen"); cfg.Playpen.Command != want {
		t.Errorf("playpen.command %q, want %q", cfg.Playpen.Command, want)
	}
}

// A project's sandbox_checkout defaults to clone, is set owner-wide and overridden per repo, and
// refuses an unknown value and workspace on a git checkout (ADR 0025).
func TestSandboxCheckout(t *testing.T) {
	t.Parallel()
	cfg, err := Load(Options{Home: home, Config: write(t, "[projects.\"o/*\"]\nsandbox_checkout = \"workspace\"\n"+
		"[projects.\"o/r\"]\nsandbox_checkout = \"clone\"\n")})
	if err != nil {
		t.Fatal(err)
	}
	for repo, want := range map[string]string{"o/r": CheckoutClone, "o/other": CheckoutWorkspace, "x/y": CheckoutClone} {
		if got := cfg.Projects.Project(repo).Checkout(); got != want {
			t.Errorf("%s: %q, want %q", repo, got, want)
		}
	}

	gitRepo, jjRepo := t.TempDir(), t.TempDir()
	if err := os.Mkdir(filepath.Join(jjRepo, ".jj"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct{ name, file, want string }{
		{"unknown", "[projects.\"o/r\"]\nsandbox_checkout = \"worktree\"\n", `projects."o/r".sandbox_checkout "worktree": want "clone" or "workspace"`},
		{"unknown owner-wide", "[projects.\"o/*\"]\nsandbox_checkout = \"x\"\n", `projects."o/*".sandbox_checkout "x"`},
		{"workspace on git", "[projects.\"o/r\"]\npath = \"" + gitRepo + "\"\nsandbox_checkout = \"workspace\"\n", "is a git checkout"},
		{"owner-wide workspace on git", "[projects.\"o/*\"]\nsandbox_checkout = \"workspace\"\n[projects.\"o/r\"]\npath = \"" + gitRepo + "\"\n", "is a git checkout"},
		{"workspace on jj", "[projects.\"o/r\"]\npath = \"" + jjRepo + "\"\nsandbox_checkout = \"workspace\"\n", ""},
		{"workspace, no checkout yet", "[projects.\"o/r\"]\npath = \"/nowhere\"\nsandbox_checkout = \"workspace\"\n", ""},
		{"clone on git", "[projects.\"o/r\"]\npath = \"" + gitRepo + "\"\n", ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			_, err := Load(Options{Home: home, Config: write(t, tt.file)})
			if tt.want == "" && err != nil || tt.want != "" && (err == nil || !strings.Contains(err.Error(), tt.want)) {
				t.Errorf("Load error = %v, want %q", err, tt.want)
			}
		})
	}
	// NoCheckouts skips inspecting checkouts on disk while still refusing unknown values.
	if _, err := Load(Options{Home: home, Config: write(t, "[projects.\"o/r\"]\npath = \""+gitRepo+"\"\nsandbox_checkout = \"workspace\"\n"), NoCheckouts: true}); err != nil {
		t.Errorf("NoCheckouts on git repo: %v", err)
	}
	if _, err := Load(Options{Home: home, Config: write(t, "[projects.\"o/r\"]\nsandbox_checkout = \"worktree\"\n"), NoCheckouts: true}); err == nil {
		t.Errorf("NoCheckouts accepted unknown sandbox_checkout")
	}
}

// publish.review is a project's or an owner's, read as the review stage with a warning naming
// the new key, and needs a model that may run tier quality-review with a channel on a sandboxed
// harness.
func TestPublishReview(t *testing.T) {
	t.Parallel()
	harnesses := "[harness.box]\nkind = \"claude\"\nsandbox = \"playpen\"\n[harness.claude]\nkind = \"claude\"\n" +
		"[account.claude]\nmodel_minter = [\"mint\"]\ngithub_minter = [\"mint\"]\n" +
		"[[model]]\nname = \"weak\"\nchannels = [{ harness = \"box\" }]\n" +
		"[[model]]\nname = \"strong\"\nchannels = [{ harness = \"claude\" }]\n"
	cfg, err := Load(Options{Home: home, Config: write(t, harnesses+"[tier_minimum]\ndefault = \"weak\"\n"+
		"[projects.\"o/*\"]\npublish = { review = true }\n[projects.\"x/y\"]\npublish = { review = true, max_lines = 9 }\n")})
	if err != nil {
		t.Fatal(err)
	}
	for repo, want := range map[string]bool{"o/r": true, "x/y": true, "x/z": false} {
		if got := cfg.StagesFor(repo).Review != nil; got != want {
			t.Errorf("%s: review %v, want %v", repo, got, want)
		}
	}
	if r := cfg.StagesFor("o/r").Review; r.Tier != ReviewTier || !slices.Equal(r.Docs, DefaultReviewDocs) {
		t.Errorf("review stage %+v", r)
	}
	if len(cfg.Warnings) != 3 || !strings.Contains(cfg.Warnings[0], `projects."o/*".publish.review is deprecated`) ||
		!strings.Contains(cfg.Warnings[0], `projects."o/*".stages.review`) || !strings.Contains(cfg.Warnings[1], `projects."x/y".stages.review`) {
		t.Errorf("warnings %q", cfg.Warnings)
	}
	_, err = Load(Options{Home: home, Config: write(t, harnesses+"[tier_minimum]\ndefault = \"weak\"\n\"quality-review\" = \"strong\"\n"+
		"[projects.\"o/*\"]\npublish = { review = true }\n")})
	if err == nil || !strings.Contains(err.Error(), `projects."o/*".publish.review`) {
		t.Errorf("a review whose tier's models run unsandboxed: %v", err)
	}
}

// ReviewTier is a tier of the worklog skill's table, which config's tiers are cut from.
func TestReviewTierIsASkillTier(t *testing.T) {
	t.Parallel()
	tiers, err := skills.Tiers()
	if err != nil || !slices.Contains(tiers, ReviewTier) {
		t.Fatalf("tiers %v, %v: no %q", tiers, err, ReviewTier)
	}
}

// A project's devenv is false by default, set owner-wide and overridden per repo, back to false too.
func TestDevenv(t *testing.T) {
	t.Parallel()
	cfg, err := Load(Options{Home: home, Config: write(t, "[projects.\"o/*\"]\ndevenv = true\n"+
		"[projects.\"o/plain\"]\ndevenv = false\n[projects.\"o/r\"]\nworkspace = \"r\"\n[projects.\"x/r\"]\ndevenv = true\n")})
	if err != nil {
		t.Fatal(err)
	}
	for repo, want := range map[string]bool{"o/other": true, "o/r": true, "o/plain": false, "x/r": true, "x/y": false} {
		if got := cfg.Projects.Project(repo).IsDevenv(); got != want {
			t.Errorf("%s: %t, want %t", repo, got, want)
		}
	}
}

// [sandbox_devshell] is the developer's library; a project's sandbox_devshell, set owner-wide and
// overridden per repo, gives names and flake references, a name resolved to its entry's flake.
// An entry with no flake or an empty marker, and a name with no entry, are refused.
func TestSandboxDevshell(t *testing.T) {
	t.Parallel()
	lib := "[sandbox_devshell.go]\nflake = \"github:o/toolbox#go\"\nmarkers = [\"go.mod\"]\n" +
		"[sandbox_devshell.base]\nflake = \"github:o/toolbox#base\"\n"
	cfg, err := Load(Options{Home: home, Config: write(t, lib+"[projects.\"o/*\"]\nsandbox_devshell = [\"base\"]\n"+
		"[projects.\"o/r\"]\nsandbox_devshell = [\"go\", \"path:/shells#rust\"]\n")})
	if err != nil {
		t.Fatal(err)
	}
	if d := cfg.SandboxDevshell["go"]; d.Flake != "github:o/toolbox#go" || !slices.Equal(d.Markers, []string{"go.mod"}) {
		t.Errorf("library go = %+v", d)
	}
	for repo, want := range map[string][]string{
		"o/r":     {"github:o/toolbox#go", "path:/shells#rust"},
		"o/other": {"github:o/toolbox#base"},
		"x/y":     nil,
	} {
		if got := cfg.DevshellRefs(repo); !slices.Equal(got, want) {
			t.Errorf("%s: %q, want %q", repo, got, want)
		}
	}
	for _, tt := range []struct{ name, file, want string }{
		{"no flake", "[sandbox_devshell.go]\nmarkers = [\"go.mod\"]\n", `sandbox_devshell."go".flake is not set`},
		{"empty marker", "[sandbox_devshell.go]\nflake = \"x\"\nmarkers = [\"\"]\n", `sandbox_devshell."go".markers`},
		{"unknown name", lib + "[projects.\"o/r\"]\nsandbox_devshell = [\"rust\"]\n", `"rust" names no [sandbox_devshell.rust] entry`},
		{"unknown name owner-wide", "[projects.\"o/*\"]\nsandbox_devshell = [\"go\"]\n", `projects."o/*".sandbox_devshell`},
		{"empty item", "[projects.\"o/r\"]\nsandbox_devshell = [\"\"]\n", "not empty"},
		{"flake reference", "[projects.\"o/r\"]\nsandbox_devshell = [\"github:o/t#Go\"]\n", ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			_, err := Load(Options{Home: home, Config: write(t, tt.file)})
			if tt.want == "" && err != nil || tt.want != "" && (err == nil || !strings.Contains(err.Error(), tt.want)) {
				t.Errorf("Load error = %v, want %q", err, tt.want)
			}
		})
	}
}

func TestUnattendedPrompt(t *testing.T) {
	t.Parallel()
	const lead = "Follow the `triage` skill: invoke it if you can, and otherwise read its `SKILL.md` from your skills directories and follow it as written."
	for _, c := range []struct{ kind, in, want string }{
		{"claude", "/triage u\n\nmore", lead + " What it is given follows.\n\nu\n\nmore"},
		{"omp", "/triage", lead},
		{"antigravity", "/triage u", "/triage u"},
		{"claude", "/src/x is broken", "/src/x is broken"},
		{"claude", "triage it", "triage it"},
	} {
		if got := (Harness{Kind: c.kind}).UnattendedPrompt(c.in); got != c.want {
			t.Errorf("%s %q: %q, want %q", c.kind, c.in, got, c.want)
		}
	}
}

func TestUnattendedLabelPrefix(t *testing.T) {
	t.Parallel()
	if got := Defaults().Dispatch.UnattendedLabelPrefix; got != DefaultUnattendedLabelPrefix {
		t.Fatalf("default UnattendedLabelPrefix = %q, want %q", got, DefaultUnattendedLabelPrefix)
	}
	// Absent key (no file, empty file, or [dispatch] without the key) keeps the built-in default.
	if cfg, err := Load(Options{Home: home, NoCheckouts: true}); err != nil {
		t.Fatalf("Load(no file): %v", err)
	} else if cfg.Dispatch.UnattendedLabelPrefix != DefaultUnattendedLabelPrefix {
		t.Errorf("Load(no file): UnattendedLabelPrefix = %q, want %q", cfg.Dispatch.UnattendedLabelPrefix, DefaultUnattendedLabelPrefix)
	}
	for _, body := range []string{"\n", "[dispatch]\nworkspace_root = \"/ws\"\n"} {
		cfg, err := Load(Options{Home: home, Config: write(t, body), NoCheckouts: true})
		if err != nil {
			t.Fatalf("Load(%q): %v", body, err)
		}
		if cfg.Dispatch.UnattendedLabelPrefix != DefaultUnattendedLabelPrefix {
			t.Errorf("Load(%q): UnattendedLabelPrefix = %q, want %q", body, cfg.Dispatch.UnattendedLabelPrefix, DefaultUnattendedLabelPrefix)
		}
	}
	// Setting an empty string turns the prefix off while keeping the default workspace_root.
	cfg, err := Load(Options{Home: home, Config: write(t, "[dispatch]\nunattended_label_prefix = \"\"\n"), NoCheckouts: true})
	if err != nil {
		t.Fatalf("Load empty prefix: %v", err)
	}
	if cfg.Dispatch.UnattendedLabelPrefix != "" {
		t.Errorf("UnattendedLabelPrefix = %q, want empty", cfg.Dispatch.UnattendedLabelPrefix)
	}
	if want := "/home/u/.local/share/quartermaster/worklog/workspaces"; cfg.Dispatch.WorkspaceRoot != want {
		t.Errorf("WorkspaceRoot = %q, want default %q", cfg.Dispatch.WorkspaceRoot, want)
	}
	// Another value replaces the default.
	cfg, err = Load(Options{Home: home, Config: write(t, "[dispatch]\nunattended_label_prefix = \"[bot]\"\n"), NoCheckouts: true})
	if err != nil {
		t.Fatalf("Load custom prefix: %v", err)
	}
	if cfg.Dispatch.UnattendedLabelPrefix != "[bot]" {
		t.Errorf("UnattendedLabelPrefix = %q, want [bot]", cfg.Dispatch.UnattendedLabelPrefix)
	}
	for _, tc := range []struct {
		name string
		raw  string
	}{
		{"newline", `"\n"`},
		{"inline newline", `"bot\n"`},
		{"carriage return", `"bot\r"`},
		{"tab", `"bot\t"`},
		{"bell", `"bot\u0007"`},
		{"escape", `"\u001b[31m"`},
		{"del", `"bot\u007f"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, err := Load(Options{
				Home:        home,
				Config:      write(t, "[dispatch]\nunattended_label_prefix = "+tc.raw+"\n"),
				NoCheckouts: true,
			})
			if err == nil || !strings.Contains(err.Error(), "dispatch.unattended_label_prefix") {
				t.Errorf("Load(%s) = %v, want error naming dispatch.unattended_label_prefix", tc.name, err)
			}
		})
	}
}

func TestUnattendedLabelPrefixes(t *testing.T) {
	t.Parallel()
	// Role names match the shared vocabulary's agent stages plus triage.
	if string(RoleImplement) != string(vocab.StageImplement) ||
		string(RoleRework) != string(vocab.StageRework) ||
		string(RoleReview) != string(vocab.StageReview) ||
		string(RoleRespond) != string(vocab.StageRespond) ||
		string(RoleTriage) != string(vocab.KindTriage) {
		t.Fatal("role names drifted from vocab stages and triage kind")
	}
	for _, bad := range []Role{"", Role(vocab.StagePublish), "other"} {
		if bad.Valid() {
			t.Errorf("Role(%q).Valid() = true, want false", bad)
		}
	}
	wantDefaults := map[Role]string{
		RoleImplement: "🤖",
		RoleRework:    "♻️",
		RoleReview:    "🔍",
		RoleRespond:   "💬",
		RoleTriage:    "🏷️",
	}
	assertPrefixes := func(t *testing.T, got Dispatch, want map[Role]string) {
		t.Helper()
		for _, role := range Roles() {
			if p := got.Prefix(role); p != want[role] {
				t.Errorf("Prefix(%q) = %q, want %q", role, p, want[role])
			}
		}
	}

	t.Run("built-in defaults", func(t *testing.T) {
		t.Parallel()
		assertPrefixes(t, Defaults().Dispatch, wantDefaults)
		cfg, err := Load(Options{Home: home, NoCheckouts: true})
		if err != nil {
			t.Fatal(err)
		}
		assertPrefixes(t, cfg.Dispatch, wantDefaults)
	})

	t.Run("implement's prefix is held once, in UnattendedLabelPrefix", func(t *testing.T) {
		t.Parallel()
		d := Defaults().Dispatch
		if _, ok := d.UnattendedLabelPrefixes[RoleImplement]; ok {
			t.Errorf("Defaults' UnattendedLabelPrefixes holds implement: %q", d.UnattendedLabelPrefixes)
		}
		d.UnattendedLabelPrefix = "X"
		want := DefaultUnattendedLabelPrefixes()
		want[RoleImplement] = "X"
		assertPrefixes(t, d, want)
	})

	t.Run("empty string turns off one role without affecting others", func(t *testing.T) {
		t.Parallel()
		for _, role := range Roles() {
			t.Run(string(role), func(t *testing.T) {
				t.Parallel()
				body := "[dispatch.unattended_label_prefixes]\n" + string(role) + " = \"\"\n"
				cfg, err := Load(Options{Home: home, Config: write(t, body), NoCheckouts: true})
				if err != nil {
					t.Fatalf("Load: %v", err)
				}
				want := DefaultUnattendedLabelPrefixes()
				want[role] = ""
				assertPrefixes(t, cfg.Dispatch, want)
			})
		}
	})

	t.Run("unattended_label_prefix alone sets implement and keeps other defaults", func(t *testing.T) {
		t.Parallel()
		for _, val := range []string{"X", ""} {
			cfg, err := Load(Options{
				Home:        home,
				Config:      write(t, "[dispatch]\nunattended_label_prefix = \""+val+"\"\n"),
				NoCheckouts: true,
			})
			if err != nil {
				t.Fatalf("Load(%q): %v", val, err)
			}
			want := DefaultUnattendedLabelPrefixes()
			want[RoleImplement] = val
			assertPrefixes(t, cfg.Dispatch, want)
		}
	})

	t.Run("implement key wins over unattended_label_prefix", func(t *testing.T) {
		t.Parallel()
		for _, impl := range []string{"Y", ""} {
			body := "[dispatch]\nunattended_label_prefix = \"X\"\n[dispatch.unattended_label_prefixes]\nimplement = \"" + impl + "\"\nreview = \"[rev]\"\n"
			cfg, err := Load(Options{Home: home, Config: write(t, body), NoCheckouts: true})
			if err != nil {
				t.Fatalf("Load(%q): %v", impl, err)
			}
			want := DefaultUnattendedLabelPrefixes()
			want[RoleImplement] = impl
			want[RoleReview] = "[rev]"
			assertPrefixes(t, cfg.Dispatch, want)
		}
	})

	t.Run("inline table merges over defaults and wins for implement", func(t *testing.T) {
		t.Parallel()
		body := "[dispatch]\nunattended_label_prefix = \"X\"\nunattended_label_prefixes = { implement = \"Z\", review = \"\" }\n"
		cfg, err := Load(Options{Home: home, Config: write(t, body), NoCheckouts: true})
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		want := DefaultUnattendedLabelPrefixes()
		want[RoleImplement] = "Z"
		want[RoleReview] = ""
		assertPrefixes(t, cfg.Dispatch, want)
	})

	t.Run("unknown role key is rejected", func(t *testing.T) {
		t.Parallel()
		for _, bad := range []string{"publish", "bogus"} {
			body := "[dispatch.unattended_label_prefixes]\n" + bad + " = \"!\"\n"
			_, err := Load(Options{Home: home, Config: write(t, body), NoCheckouts: true})
			if err == nil || !strings.Contains(err.Error(), "dispatch.unattended_label_prefixes."+bad) {
				t.Errorf("Load(%q) = %v, want error naming dispatch.unattended_label_prefixes.%s", bad, err, bad)
			}
		}
	})

	t.Run("control characters rejected per role", func(t *testing.T) {
		t.Parallel()
		body := "[dispatch.unattended_label_prefixes]\nreview = \"rev\\n\"\n"
		_, err := Load(Options{Home: home, Config: write(t, body), NoCheckouts: true})
		if err == nil || !strings.Contains(err.Error(), "dispatch.unattended_label_prefixes.review") {
			t.Errorf("Load = %v, want error naming dispatch.unattended_label_prefixes.review", err)
		}
	})
}

// A project's `stages` table says which stages run and each one's tier and documents; a repo's
// replaces its owner's.
func TestStages(t *testing.T) {
	t.Parallel()
	harnesses := "[harness.box]\nkind = \"claude\"\nsandbox = \"playpen\"\n" +
		"[account.claude]\nmodel_minter = [\"mint\"]\ngithub_minter = [\"mint\"]\n" +
		"[[model]]\nname = \"weak\"\nchannels = [{ harness = \"box\" }]\n[tier_minimum]\ndefault = \"weak\"\n"
	cfg, err := Load(Options{Home: home, Config: write(t, harnesses+
		"[projects.\"o/*\"]\nstages = { review = { tier = \"design\", docs = [\"docs/design/\", \"X.md\"] } }\n"+
		"[projects.\"o/off\"]\nstages = {}\n[projects.\"x/y\".stages.review]\ndocs = []\nrounds = 1\n[projects.\"x/bare\"]\nstages = { review = {} }\n")})
	if err != nil {
		t.Fatal(err)
	}
	if o, x := cfg.StagesFor("o/r").Review, cfg.StagesFor("x/y").Review; o.MaxRounds() != 2 || x.MaxRounds() != 1 {
		t.Errorf("rounds %d and %d, want the default 2 and 1", o.MaxRounds(), x.MaxRounds())
	}
	if r := cfg.StagesFor("o/r").Review; r == nil || r.Tier != "design" || !slices.Equal(r.Docs, []string{"docs/design/", "X.md"}) {
		t.Errorf("o/r: %+v", r)
	}
	if r := cfg.StagesFor("x/y").Review; r == nil || r.Tier != ReviewTier || r.Docs == nil || len(r.Docs) != 0 {
		t.Errorf("x/y: %+v", r)
	}
	if r := cfg.StagesFor("x/bare").Review; r == nil || r.Tier != "quality-review" {
		t.Errorf("x/bare: %+v, want tier quality-review", r)
	}
	for _, repo := range []string{"o/off", "z/z"} {
		if r := cfg.StagesFor(repo).Review; r != nil {
			t.Errorf("%s: %+v", repo, r)
		}
	}
	if len(cfg.Warnings) != 1 || cfg.Stages.OptOutLabel != DefaultOptOutLabel || DefaultOptOutLabel != "no-stages" {
		t.Errorf("warnings %q, label %q", cfg.Warnings, cfg.Stages.OptOutLabel)
	}
	if cfg, err := Load(Options{Home: home, Config: write(t, "[stages]\nopt_out_label = \"quick\"\n")}); err != nil || cfg.Stages.OptOutLabel != "quick" {
		t.Errorf("label %q, %v", cfg.Stages.OptOutLabel, err)
	}
	for _, c := range []struct{ in, want string }{
		{"[stages]\nopt_out_label = \"a,b\"\n", "stages.opt_out_label"},
		{"[projects.\"o/r\".stages.rework]\ntier = \"nope\"\n", "stages.rework.tier"},
		{"[projects.\"o/r\".stages.review]\ntier = \"nope\"\n", "not a tier"},
		{"[projects.\"o/r\".stages.review]\ndocs = [\"../x\"]\n", "not a path inside the repository"},
		{"[projects.\"o/r\".stages.review]\ndocs = [\":(top)x\"]\n", "not a path inside the repository"},
		{"[projects.\"o/r\".stages.review]\nrounds = 0\n", "at least 1"},
		{"[projects.\"o/r\".stages.review]\ncap = 2\n", "unknown key"},
		{"[projects.\"o/r\".stages.other]\n", "unknown key"},
	} {
		if _, err := Load(Options{Home: home, Config: write(t, harnesses+c.in)}); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%q: %v, want %q", c.in, err, c.want)
		}
	}
	_, err = Load(Options{Home: home, Config: write(t, "[projects.\"o/r\".stages.review]\n")})
	if err == nil || !strings.Contains(err.Error(), "the reviewer runs sandboxed") {
		t.Errorf("an unsandboxed review: %v", err)
	}
}

func TestRefreshConfig(t *testing.T) {
	t.Parallel()
	if DefaultKeptTabAfter != 15*time.Minute {
		t.Fatalf("DefaultKeptTabAfter = %v, want 15m", DefaultKeptTabAfter)
	}
	if DefaultBlockedAfter != 2*time.Minute {
		t.Fatalf("DefaultBlockedAfter = %v, want 2m", DefaultBlockedAfter)
	}
	cfg, err := Load(Options{Home: home, Config: write(t, "[refresh]\nkept_tab_after = \"5m\"\nblocked_after = \"90s\"\nheld_after = \"1h\"\n")})
	if err != nil {
		t.Fatal(err)
	}
	if time.Duration(cfg.Refresh.KeptTabAfter) != 5*time.Minute {
		t.Errorf("kept_tab_after = %v, want 5m", time.Duration(cfg.Refresh.KeptTabAfter))
	}
	if time.Duration(cfg.Refresh.BlockedAfter) != 90*time.Second {
		t.Errorf("blocked_after = %v, want 90s", time.Duration(cfg.Refresh.BlockedAfter))
	}
	if time.Duration(cfg.Refresh.HeldAfter) != time.Hour {
		t.Errorf("held_after = %v, want 1h", time.Duration(cfg.Refresh.HeldAfter))
	}
	for _, bad := range []string{
		"[refresh]\nkept_tab_after = \"0s\"\n",
		"[refresh]\nkept_tab_after = \"-5m\"\n",
		"[refresh]\nkept_tab_after = \"nope\"\n",
		"[refresh]\nblocked_after = \"0s\"\n",
		"[refresh]\nblocked_after = \"-1m\"\n",
		"[refresh]\nblocked_after = \"nope\"\n",
		"[refresh]\nheld_after = \"0s\"\n",
		"[refresh]\nother = \"1m\"\n",
	} {
		if _, err := Load(Options{Home: home, Config: write(t, bad)}); err == nil {
			t.Errorf("%q: loaded without error", bad)
		}
	}
}

// A project names its Jira project, a site has credentials, and one Jira project is one repository's.
func TestLoadProjectJira(t *testing.T) {
	t.Parallel()
	site := "[jira.acme]\nemail = \"ann@example.com\"\napi_token_command = [\"k\"]\n"
	repo := "[projects.\"o/r\"]\naccounts = [\"claude\"]\njira = { project = \"acme/ENG\", in_progress = \"Doing\", done = \"Done\" }\n"
	for _, tt := range []struct{ name, file, want string }{
		{"valid", site + repo, ""},
		{"no accounts", site + "[projects.\"o/r\"]\njira = { project = \"acme/ENG\" }\n", `projects."o/r".accounts`},
		{"the owner's accounts", site + "[projects.\"o/*\"]\naccounts = [\"claude\"]\n[projects.\"o/r\"]\njira = { project = \"acme/ENG\", in_progress = \"Doing\" }\n", ""},
		{"a trusted author", site + "trusted_authors = [\"jira:712020:ab\"]\n" + repo, ""},
		{"a trusted author of no tracker", site + "trusted_authors = [\"712020:ab\"]\n" + repo, "jira:<accountId>"},
		{"no credentials", repo, "[jira.acme]"},
		{"no email", "[jira.acme]\napi_token_command = [\"k\"]\n" + repo, "email"},
		{"no command", "[jira.acme]\nemail = \"ann@example.com\"\n" + repo, "api_token_command"},
		{"not a project", site + "[projects.\"o/r\"]\njira = { project = \"ENG\" }\n", `jira project "ENG"`},
		{"unknown key", site + "[projects.\"o/r\"]\njira = { project = \"acme/ENG\", x = \"x\" }\n", "unknown key"},
		{"with linear", site + "[linear.acme]\napi_key_command = [\"k\"]\n[projects.\"o/r\"]\njira = { project = \"acme/ENG\" }\nlinear = { team = \"acme/ENG\" }\n", "linear"},
		{"two repositories", site + repo + "[projects.\"o/s\"]\njira = { project = \"acme/ENG\" }\n", "acme/ENG"},
		{"an owner's table", site + "[projects.\"o/*\"]\njira = { project = \"acme/ENG\" }\n", "jira"},
	} {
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
			if got := cfg.Jira["acme"].Trusted(); strings.Contains(tt.file, "trusted") && !slices.Equal(got, []string{"712020:ab"}) {
				t.Errorf("trusted %q", got)
			}
			ref := tracker.Ref{Site: "acme", Team: "ENG", N: 1}
			if j := cfg.Projects.Repos["o/r"].Jira; j == nil || j.InProgress != "Doing" || j.InReview != "" || cfg.Projects.JiraRepo(ref) != "o/r" {
				t.Errorf("Jira = %+v, repo %q", j, cfg.Projects.JiraRepo(ref))
			}
			if cfg.Projects.CheckRepo(ref, "o/r") != nil || cfg.Projects.CheckRepo(ref, "o/s") == nil {
				t.Error("the ticket is o/r's alone")
			}
		})
	}
}

// The fetch of trunk is off unless the file turns it on, whatever else its table sets.
func TestFetchTrunk(t *testing.T) {
	t.Parallel()
	for body, want := range map[string]bool{"[dispatch]\nworkspace_root = \"/ws\"\n": false, "[dispatch]\nfetch_trunk = true\n": true} {
		cfg, err := Load(Options{Home: "/home/u", Config: write(t, body), NoCheckouts: true})
		if err != nil {
			t.Fatal(err)
		}
		if cfg.Dispatch.FetchTrunk != want || cfg.Dispatch.WorkspaceRoot == "" {
			t.Errorf("%q: %+v", body, cfg.Dispatch)
		}
	}
}
