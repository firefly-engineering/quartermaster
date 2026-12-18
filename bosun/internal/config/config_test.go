package config

import (
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/firefly-engineering/quartermaster/internal/tracker"
	"github.com/firefly-engineering/quartermaster/skills"
)

func write(t *testing.T, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "bosun.toml")
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestLoad(t *testing.T) {
	t.Parallel()
	missing := filepath.Join(t.TempDir(), "absent.toml")
	tests := []struct {
		name    string
		opts    Options
		wantErr string
	}{
		{"no path", Options{Home: "/home/u"}, ""},
		{"missing default is fine", Options{Home: "/home/u", DefaultPath: missing}, ""},
		{"missing --config is an error", Options{Home: "/home/u", Config: missing}, "no such file"},
		{"empty file", Options{Home: "/home/u", Config: write(t, "")}, ""},
		{"unknown key", Options{Home: "/home/u", Config: write(t, "bogus = 1\nother = 2\n")}, "unknown key bogus, other"},
		{"bad toml", Options{Home: "/home/u", Config: write(t, "= =")}, "bosun.toml"},
		{"relative path", Options{Home: "/home/u", Config: "bosun.toml"}, "not an absolute path"},
		{"--config replaces the default", Options{Home: "/home/u", DefaultPath: write(t, "bogus = 1"), Config: write(t, "")}, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			_, err := Load(tt.opts)
			switch {
			case tt.wantErr == "" && err != nil:
				t.Fatalf("Load: %v", err)
			case tt.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tt.wantErr)):
				t.Fatalf("Load error = %v, want %q", err, tt.wantErr)
			}
		})
	}
}

func TestLoadProjects(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name, toml, wantErr string
	}{
		{"team only", "[projects.\"a/b\"]\nlinear = { team = \"acme/ENG\" }\n", ""},
		{"team and project", "[projects.\"a/b\"]\nlinear = { team = \"acme/ENG\", project = \"Q4\" }\n", ""},
		{"no linear", "[projects.\"a/b\"]\n", ""},
		{"bad repo key", "[projects.\"ab\"]\n", `projects."ab"`},
		{"bare team key", "[projects.\"a/b\"]\nlinear = { team = \"ENG\" }\n", "want <workspace>/<TEAM>"},
		{"lowercase team", "[projects.\"a/b\"]\nlinear = { team = \"acme/eng\" }\n", "want <workspace>/<TEAM>"},
		{"uppercase workspace", "[projects.\"a/b\"]\nlinear = { team = \"Acme/ENG\" }\n", "want <workspace>/<TEAM>"},
		{"missing team", "[projects.\"a/b\"]\nlinear = { project = \"Q4\" }\n", "want <workspace>/<TEAM>"},
		{"empty project", "[projects.\"a/b\"]\nlinear = { team = \"acme/ENG\", project = \"\" }\n", "project is empty"},
		{"unknown linear key", "[projects.\"a/b\"]\nlinear = { team = \"acme/ENG\", bogus = 1 }\n", "unknown key projects.\"a/b\".linear.bogus"},
		{"unknown project key", "[projects.\"a/b\"]\nbogus = 1\n", "unknown key projects.\"a/b\".bogus"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			cfg, err := Load(Options{Home: "/home/u", Config: write(t, tt.toml)})
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("Load error = %v, want %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("Load: %v", err)
			}
			if len(cfg.Projects) != 1 {
				t.Fatalf("Projects = %v", cfg.Projects)
			}
		})
	}
}

func TestLoadLinearValues(t *testing.T) {
	t.Parallel()
	cfg, err := Load(Options{Home: "/home/u", Config: write(t, "[projects.\"a/b\"]\nlinear = { team = \"acme/ENG\", project = \"Q4\" }\n[projects.\"a/c\"]\nlinear = { team = \"acme/ENG\" }\n")})
	if err != nil {
		t.Fatal(err)
	}
	if l := cfg.Projects["a/b"].Linear; l == nil || l.Team != "acme/ENG" || l.Project == nil || *l.Project != "Q4" {
		t.Errorf("a/b linear = %+v", l)
	}
	if l := cfg.Projects["a/c"].Linear; l == nil || l.Project != nil {
		t.Errorf("a/c linear = %+v", l)
	}
}

func TestAutoMerge(t *testing.T) {
	t.Parallel()
	const ok = "[projects.\"o/r\".auto_merge]\ndeny = [\".github/workflows/**\"]\nallow = [\"docs/**\"]\nmax_files = 5\nmax_lines = 200\n"
	cfg, err := Load(Options{Home: "/home/u", Config: write(t, ok)})
	if err != nil {
		t.Fatal(err)
	}
	am := cfg.Projects["o/r"].AutoMerge
	if am == nil || am.MaxFiles != 5 || am.MaxLines != 200 || am.Deny[0] != ".github/workflows/**" || am.Allow[0] != "docs/**" {
		t.Fatalf("auto_merge = %+v", am)
	}
	tests := []struct{ name, toml, want string }{
		{"no max_files", "[projects.\"o/r\".auto_merge]\nmax_lines = 1\n", "auto_merge.max_files: want 1 or more"},
		{"zero max_lines", "[projects.\"o/r\".auto_merge]\nmax_files = 1\nmax_lines = 0\n", "max_lines: want 1 or more"},
		{"bad deny glob", "[projects.\"o/r\".auto_merge]\nmax_files = 1\nmax_lines = 1\ndeny = [\"[\"]\n", "deny: pattern"},
		{"bad allow glob", "[projects.\"o/r\".auto_merge]\nmax_files = 1\nmax_lines = 1\nallow = [\"a/[\"]\n", "allow: pattern"},
		{"bad repo key", "[projects.\"repo\"]\n", "want owner/repo"},
		{"unknown key", "[projects.\"o/r\".auto_merge]\nmax_files = 1\nmax_lines = 1\nbogus = 1\n", "unknown key"},
		{"relative worklog config", "[worklog]\nconfig = \"w.toml\"\n", "not an absolute path"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			_, err := Load(Options{Home: "/home/u", Config: write(t, tt.toml)})
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("Load error = %v, want %q", err, tt.want)
			}
		})
	}
	// A project with no auto_merge is allowed, and has none.
	cfg, err = Load(Options{Home: "/home/u", Config: write(t, "[projects.\"o/r\"]\n[worklog]\ncommand = \"wl\"\n")})
	if err != nil || cfg.Projects["o/r"].AutoMerge != nil || cfg.Worklog.Command != "wl" {
		t.Fatalf("Load = %+v, %v", cfg, err)
	}
}

func TestFilter(t *testing.T) {
	t.Parallel()
	const projects = "[projects.\"o/r\"]\n[projects.\"o/s\"]\n"
	tests := []struct {
		name, toml string
		r, s       []string // the effective assignees of o/r and o/s
		wantErr    string
	}{
		{"none", projects, nil, nil, ""},
		{"top-level applies to every project", "[filter]\nassignee = [\"me\", \"ann\"]\n" + projects,
			[]string{"me", "ann"}, []string{"me", "ann"}, ""},
		{"a project's replaces it whole", "[filter]\nassignee = [\"me\"]\n[projects.\"o/r\".filter]\nassignee = [\"ann\"]\n[projects.\"o/s\"]\n",
			[]string{"ann"}, []string{"me"}, ""},
		{"an empty project filter lifts the default", "[filter]\nassignee = [\"me\"]\n[projects.\"o/r\"]\nfilter = {}\n[projects.\"o/s\"]\n",
			nil, []string{"me"}, ""},
		{"a project's alone", "[projects.\"o/r\"]\nfilter = { assignee = [\"me\"] }\n[projects.\"o/s\"]\n",
			[]string{"me"}, nil, ""},
		{"empty assignee is no filter", "[filter]\nassignee = []\n" + projects, nil, nil, ""},
		{"unknown top-level filter key", "[filter]\nlabel = [\"x\"]\n" + projects, nil, nil, "unknown key filter.label"},
		{"unknown project filter key", "[projects.\"o/r\".filter]\nbogus = 1\n", nil, nil, "unknown key projects.\"o/r\".filter.bogus"},
		{"empty login", "[filter]\nassignee = [\"me\", \"\"]\n", nil, nil, "filter.assignee: an empty login"},
		{"empty project login", "[projects.\"o/r\".filter]\nassignee = [\" \"]\n", nil, nil, "projects.\"o/r\".filter.assignee: an empty login"},
		{"assignee not a list", "[filter]\nassignee = \"me\"\n", nil, nil, "bosun.toml"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			cfg, err := Load(Options{Home: "/home/u", Config: write(t, tt.toml)})
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("Load error = %v, want %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("Load: %v", err)
			}
			if got := cfg.ProjectFilter("o/r").Assignees; !slices.Equal(got, tt.r) {
				t.Errorf("o/r assignees %q, want %q", got, tt.r)
			}
			if got := cfg.ProjectFilter("o/s").Assignees; !slices.Equal(got, tt.s) {
				t.Errorf("o/s assignees %q, want %q", got, tt.s)
			}
		})
	}
}

func TestNativeFilter(t *testing.T) {
	t.Parallel()
	const projects = "[projects.\"o/r\"]\n[projects.\"o/s\"]\n"
	tests := []struct {
		name, toml string
		r, s       tracker.Filter // the effective filter of o/r and o/s
		wantErr    string
	}{
		{"github query", "[filter]\ngithub = \"label:backend -label:blocked\"\n" + projects,
			tracker.Filter{GitHub: "label:backend -label:blocked"}, tracker.Filter{GitHub: "label:backend -label:blocked"}, ""},
		{"linear table, nested", "[filter]\nlinear = { priority = { lte = 2 }, project = { name = { eq = \"Q4\" } } }\n" + projects,
			tracker.Filter{Linear: map[string]any{"priority": map[string]any{"lte": int64(2)}, "project": map[string]any{"name": map[string]any{"eq": "Q4"}}}},
			tracker.Filter{Linear: map[string]any{"priority": map[string]any{"lte": int64(2)}, "project": map[string]any{"name": map[string]any{"eq": "Q4"}}}}, ""},
		{"a project's filter replaces the native ones whole",
			"[filter]\ngithub = \"label:a\"\nassignee = [\"me\"]\n[projects.\"o/r\".filter]\ngithub = \"label:b\"\n[projects.\"o/s\"]\n",
			tracker.Filter{GitHub: "label:b"}, tracker.Filter{Assignees: []string{"me"}, GitHub: "label:a"}, ""},
		{"alongside assignee", "[projects.\"o/r\".filter]\nassignee = [\"me\"]\ngithub = \"no:milestone\"\n[projects.\"o/s\"]\n",
			tracker.Filter{Assignees: []string{"me"}, GitHub: "no:milestone"}, tracker.Filter{}, ""},
		{"empty linear table is none", "[filter]\nlinear = {}\n" + projects, tracker.Filter{Linear: map[string]any{}}, tracker.Filter{Linear: map[string]any{}}, ""},
		{"empty github", "[filter]\ngithub = \"\"\n" + projects, tracker.Filter{}, tracker.Filter{}, ""},
		{"blank github", "[filter]\ngithub = \"  \"\n", tracker.Filter{}, tracker.Filter{}, "filter.github: a blank query"},
		{"blank project github", "[projects.\"o/r\".filter]\ngithub = \"\\t\"\n", tracker.Filter{}, tracker.Filter{}, "projects.\"o/r\".filter.github: a blank query"},
		{"linear not a table", "[filter]\nlinear = \"priority\"\n", tracker.Filter{}, tracker.Filter{}, "filter.linear: want a table"},
		{"linear a list", "[projects.\"o/r\".filter]\nlinear = [1]\n", tracker.Filter{}, tracker.Filter{}, "projects.\"o/r\".filter.linear: want a table"},
		{"github not a string", "[filter]\ngithub = [\"x\"]\n", tracker.Filter{}, tracker.Filter{}, "bosun.toml"},
		{"beadwork flags", "[filter]\nbeadwork = [\"--label\", \"backend\", \"--priority\", \"1\"]\n" + projects,
			tracker.Filter{Beadwork: []string{"--label", "backend", "--priority", "1"}}, tracker.Filter{Beadwork: []string{"--label", "backend", "--priority", "1"}}, ""},
		{"a project's beadwork replaces the top-level filter whole",
			"[filter]\nassignee = [\"me\"]\nbeadwork = [\"--type\", \"bug\"]\n[projects.\"o/r\".filter]\nbeadwork = [\"--grep\", \"x\"]\n[projects.\"o/s\"]\n",
			tracker.Filter{Beadwork: []string{"--grep", "x"}}, tracker.Filter{Assignees: []string{"me"}, Beadwork: []string{"--type", "bug"}}, ""},
		{"beadwork flag not allowed", "[filter]\nbeadwork = [\"--status\", \"closed\"]\n", tracker.Filter{}, tracker.Filter{}, "filter.beadwork: "},
		{"project beadwork flag not allowed", "[projects.\"o/r\".filter]\nbeadwork = [\"--all\"]\n", tracker.Filter{}, tracker.Filter{}, "projects.\"o/r\".filter.beadwork: "},
		{"beadwork flag without value", "[filter]\nbeadwork = [\"--label\"]\n", tracker.Filter{}, tracker.Filter{}, "filter.beadwork: --label: want a value"},
		{"beadwork not a list", "[filter]\nbeadwork = \"--label x\"\n", tracker.Filter{}, tracker.Filter{}, "bosun.toml"},
		{"unknown key still fails", "[filter]\ngithub = \"x\"\njira = \"y\"\n", tracker.Filter{}, tracker.Filter{}, "unknown key filter.jira"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			cfg, err := Load(Options{Home: "/home/u", Config: write(t, tt.toml)})
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("Load error = %v, want %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("Load: %v", err)
			}
			if got := cfg.ProjectFilter("o/r"); !reflect.DeepEqual(got, tt.r) {
				t.Errorf("o/r filter %+v, want %+v", got, tt.r)
			}
			if got := cfg.ProjectFilter("o/s"); !reflect.DeepEqual(got, tt.s) {
				t.Errorf("o/s filter %+v, want %+v", got, tt.s)
			}
		})
	}
}

func TestLoadDispatch(t *testing.T) {
	t.Parallel()
	tiers, err := skills.Tiers()
	if err != nil || len(tiers) == 0 {
		t.Fatalf("tiers: %v, %v", tiers, err)
	}
	tier := tiers[0]
	proj := "[projects.\"a/b\".dispatch]\ntier = \"" + tier + "\"\nmax = 2\n"
	tests := []struct {
		name, toml, wantErr string
	}{
		{"opted in", "[dispatch]\nmax = 3\n" + proj, ""},
		{"weight", "[dispatch]\nmax = 3\n" + proj + "weight = -5\n", ""},
		{"no dispatch table is fine", "[projects.\"a/b\"]\n", ""},
		{"max_in_review", "[dispatch]\nmax = 3\nmax_in_review = 2\n" + proj, ""},
		{"max_in_review zero", "[dispatch]\nmax = 3\nmax_in_review = 0\n" + proj, "dispatch.max_in_review: want 1 or more"},
		{"no global cap", proj, "dispatch.max is required"},
		{"global cap zero", "[dispatch]\nmax = 0\n" + proj, "dispatch.max: want 1 or more"},
		{"no tier", "[dispatch]\nmax = 3\n[projects.\"a/b\".dispatch]\nmax = 2\n", "tier is required"},
		{"unknown tier", "[dispatch]\nmax = 3\n[projects.\"a/b\".dispatch]\ntier = \"nope\"\nmax = 2\n", `tier "nope": not a tier`},
		{"no project cap", "[dispatch]\nmax = 3\n[projects.\"a/b\".dispatch]\ntier = \"" + tier + "\"\n", "max: required"},
		{"unknown key", "[dispatch]\nmax = 3\nbogus = 1\n" + proj, "unknown key dispatch.bogus"},
		{"unknown project key", "[dispatch]\nmax = 3\n" + proj + "bogus = 1\n", "unknown key projects.\"a/b\".dispatch.bogus"},
		{"linear team needs its workspace", "[dispatch]\nmax = 3\n" + proj + "[projects.\"a/b\"]\nlinear = { team = \"acme/ENG\" }\n", "needs a [linear.acme]"},
		{"linear team with its workspace", "[dispatch]\nmax = 3\n[linear.acme]\napi_key_command = [\"k\", \"get\"]\n" + proj + "[projects.\"a/b\"]\nlinear = { team = \"acme/ENG\" }\n", ""},
		{"linear without a command", "[linear.acme]\n", "linear.\"acme\".api_key_command is not set"},
		{"linear empty command", "[linear.acme]\napi_key_command = [\"\"]\n", "api_key_command is not set"},
		{"auto_merge linear team needs its workspace", "[projects.\"a/b\"]\nlinear = { team = \"acme/ENG\" }\n[projects.\"a/b\".auto_merge]\nmax_files = 1\nmax_lines = 1\n", "auto_merge: its Linear team \"acme/ENG\" needs a [linear.acme]"},
		{"auto_merge linear team with its workspace", "[linear.acme]\napi_key_command = [\"k\"]\n[projects.\"a/b\"]\nlinear = { team = \"acme/ENG\" }\n[projects.\"a/b\".auto_merge]\nmax_files = 1\nmax_lines = 1\n", ""},
		{"merge-only linear needs no workspace", "[projects.\"a/b\"]\nlinear = { team = \"acme/ENG\" }\n", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			_, err := Load(Options{Home: "/home/u", Config: write(t, tt.toml)})
			switch {
			case tt.wantErr == "" && err != nil:
				t.Fatalf("Load: %v", err)
			case tt.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tt.wantErr)):
				t.Fatalf("Load error = %v, want %q", err, tt.wantErr)
			}
		})
	}
	cfg, err := Load(Options{Home: "/home/u", Config: write(t, "[dispatch]\nmax = 3\n[linear.acme]\napi_key_command = [\"k\", \"get\"]\n"+proj+"weight = 7\n")})
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.Projects["a/b"].Dispatch; got == nil || *got != (Dispatch{Tier: tier, Weight: 7, Max: 2}) || cfg.Dispatch.Max != 3 ||
		!slices.Equal(cfg.Linear["acme"].APIKeyCommand, []string{"k", "get"}) {
		t.Errorf("config = %+v", cfg)
	}
}

func TestLoadPrivate(t *testing.T) {
	t.Parallel()
	tests := []struct{ name, toml, wantErr string }{
		{"valid", "[projects.\"a/b\"]\nprivate = { remote = \"private\" }\n", ""},
		{"origin", "[projects.\"a/b\"]\nprivate = { remote = \"origin\" }\n", `projects."a/b".private: remote "origin" is the project's public remote`},
		{"no remote", "[projects.\"a/b\"]\nprivate = {}\n", "remote is not set"},
		{"path is gone", "[projects.\"a/b\"]\npath = \"/src/a/b\"\nprivate = { remote = \"private\" }\n", "unknown key projects.\"a/b\".path"},
		{"unknown key", "[projects.\"a/b\"]\nprivate = { remote = \"p\", url = \"x\" }\n", "unknown key projects.\"a/b\".private.url"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			cfg, err := Load(Options{Home: "/home/u", Config: write(t, tt.toml)})
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("Load error = %v, want %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if p := cfg.Projects["a/b"].Private; p == nil || p.Remote != "private" {
				t.Errorf("Private = %+v", p)
			}
		})
	}
}

func TestLoadProjectsRoot(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name, toml, home, root, wantErr string
	}{
		{"default", "", "/home/u", "/home/u/src/github.com", ""},
		{"override", "[projects]\nroot = \"/srv/code\"\n", "/home/u", "/srv/code", ""},
		{"override with ~", "[projects]\nroot = \"~/code\"\n", "/home/u", "/home/u/code", ""},
		{"beside a project", "[projects]\nroot = \"/srv/code\"\n[projects.\"a/b\"]\nprivate = { remote = \"p\" }\n", "/home/u", "/srv/code", ""},
		{"no home", "", "", "", "projects.root"},
		{"relative", "[projects]\nroot = \"code\"\n", "/home/u", "", "not an absolute path"},
		{"not a string", "[projects]\nroot = 3\n", "/home/u", "", "projects.root"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			cfg, err := Load(Options{Home: tt.home, Config: write(t, tt.toml)})
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("Load error = %v, want %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if cfg.ProjectsRoot != tt.root || cfg.Checkout("a/b") != tt.root+"/a/b" {
				t.Errorf("root = %q, checkout = %q", cfg.ProjectsRoot, cfg.Checkout("a/b"))
			}
		})
	}
}
