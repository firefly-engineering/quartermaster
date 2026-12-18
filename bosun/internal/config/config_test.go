package config

import (
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/firefly-engineering/quartermaster/internal/tracker"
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
		{"no path", Options{}, ""},
		{"missing default is fine", Options{DefaultPath: missing}, ""},
		{"missing --config is an error", Options{Config: missing}, "no such file"},
		{"empty file", Options{Config: write(t, "")}, ""},
		{"unknown key", Options{Config: write(t, "bogus = 1\nother = 2\n")}, "unknown key bogus, other"},
		{"bad toml", Options{Config: write(t, "= =")}, "bosun.toml"},
		{"relative path", Options{Config: "bosun.toml"}, "not an absolute path"},
		{"--config replaces the default", Options{DefaultPath: write(t, "bogus = 1"), Config: write(t, "")}, ""},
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
			cfg, err := Load(Options{Config: write(t, tt.toml)})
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
	cfg, err := Load(Options{Config: write(t, "[projects.\"a/b\"]\nlinear = { team = \"acme/ENG\", project = \"Q4\" }\n[projects.\"a/c\"]\nlinear = { team = \"acme/ENG\" }\n")})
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
	cfg, err := Load(Options{Config: write(t, ok)})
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
			_, err := Load(Options{Config: write(t, tt.toml)})
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("Load error = %v, want %q", err, tt.want)
			}
		})
	}
	// A project with no auto_merge is allowed, and has none.
	cfg, err = Load(Options{Config: write(t, "[projects.\"o/r\"]\n[worklog]\ncommand = \"wl\"\n")})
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
			cfg, err := Load(Options{Config: write(t, tt.toml)})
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
		{"unknown key still fails", "[filter]\ngithub = \"x\"\njira = \"y\"\n", tracker.Filter{}, tracker.Filter{}, "unknown key filter.jira"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			cfg, err := Load(Options{Config: write(t, tt.toml)})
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
