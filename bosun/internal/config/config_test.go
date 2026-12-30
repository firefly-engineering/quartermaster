package config

import (
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/firefly-engineering/quartermaster/internal/quota"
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
		{"no linear", "[projects.\"a/b\"]\n", ""},
		{"linear moved to the worklog", "[projects.\"a/b\"]\nlinear = { team = \"acme/ENG\" }\n", "linear: moved to worklog.toml"},
		{"linear table moved to the worklog", "[projects.\"a/b\".linear]\nteam = \"acme/ENG\"\nproject = \"Q4\"\n", "linear: moved to worklog.toml"},
		{"jira is the worklog's", "[projects.\"a/b\"]\njira = { project = \"acme/ENG\" }\n", "jira: declare it in worklog.toml"},
		{"jira table is the worklog's", "[projects.\"a/b\".jira]\nproject = \"acme/ENG\"\n", "jira: declare it in worklog.toml"},
		{"jira site with no email", "[jira.acme]\napi_token_command = [\"k\"]\n", `jira."acme".email is not set`},
		{"jira site with no command", "[jira.acme]\nemail = \"a@example.com\"\n", `jira."acme".api_token_command is not set`},
		{"empty linear moved to the worklog", "[projects.\"a/b\"]\nlinear = {}\n", "linear: moved to worklog.toml"},
		{"bad repo key", "[projects.\"ab\"]\n", `projects."ab"`},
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

func TestResolveLinear(t *testing.T) {
	t.Parallel()
	q4 := "Q4"
	const key = "[linear.acme]\napi_key_command = [\"k\"]\n"
	const merge = "[projects.\"a/b\".auto_merge]\nmax_files = 1\nmax_lines = 1\n"
	tests := []struct {
		name, toml string
		byRepo     map[string]LinearSource
		wantErr    string
	}{
		{"team only", "[projects.\"a/b\"]\n", map[string]LinearSource{"a/b": {Team: "acme/ENG"}}, ""},
		{"team and project", "[projects.\"a/b\"]\n", map[string]LinearSource{"a/b": {Team: "acme/ENG", Project: &q4}}, ""},
		{"none", "[projects.\"a/b\"]\n", nil, ""},
		{"bare team key", "[projects.\"a/b\"]\n", map[string]LinearSource{"a/b": {Team: "ENG"}}, "want <workspace>/<TEAM>"},
		{"lowercase team", "[projects.\"a/b\"]\n", map[string]LinearSource{"a/b": {Team: "acme/eng"}}, "want <workspace>/<TEAM>"},
		{"empty project", "[projects.\"a/b\"]\n", map[string]LinearSource{"a/b": {Team: "acme/ENG", Project: new(string)}}, "project is empty"},
		{"merge-only needs no workspace", "[projects.\"a/b\"]\n", map[string]LinearSource{"a/b": {Team: "acme/ENG"}}, ""},
		{"dispatch needs its workspace", "[dispatch]\nmax = 3\n[projects.\"a/b\".dispatch]\ntier = \"" + firstTier(t) + "\"\nmax = 2\n",
			map[string]LinearSource{"a/b": {Team: "acme/ENG"}}, `projects."a/b".dispatch: its Linear team "acme/ENG" (from the worklog) needs a [linear.acme]`},
		{"dispatch with its workspace", key + "[dispatch]\nmax = 3\n[projects.\"a/b\".dispatch]\ntier = \"" + firstTier(t) + "\"\nmax = 2\n",
			map[string]LinearSource{"a/b": {Team: "acme/ENG"}}, ""},
		{"auto_merge needs its workspace", merge, map[string]LinearSource{"a/b": {Team: "acme/ENG"}}, `auto_merge: its Linear team "acme/ENG" (from the worklog) needs a [linear.acme]`},
		{"auto_merge with its workspace", key + merge, map[string]LinearSource{"a/b": {Team: "acme/ENG"}}, ""},
		{"a repo that is no project is left out", "[projects.\"a/b\"]\n", map[string]LinearSource{"x/y": {Team: "ENG"}}, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			cfg, err := Load(Options{Home: "/home/u", Config: write(t, tt.toml)})
			if err != nil {
				t.Fatalf("Load: %v", err)
			}
			err = cfg.ResolveLinear(tt.byRepo)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("ResolveLinear error = %v, want %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got, want := cfg.Projects["a/b"].Linear, tt.byRepo["a/b"]; (got == nil) != (tt.byRepo["a/b"] == LinearSource{}) || (got != nil && !reflect.DeepEqual(*got, want)) {
				t.Errorf("a/b linear = %+v, want %+v", got, want)
			}
			if _, ok := cfg.Projects["x/y"]; ok {
				t.Error("a repo that is no project became one")
			}
		})
	}
}

func TestResolveAccounts(t *testing.T) {
	t.Parallel()
	cfg, err := Load(Options{Home: "/home/u", Config: write(t, "[projects.\"work/app\"]\n[projects.\"me/app\"]\n")})
	if err != nil {
		t.Fatal(err)
	}
	cfg.ResolveAccounts(func(repo string) []string {
		if repo == "work/app" {
			return []string{"work"}
		}
		return []string{"claude"}
	})
	if got, want := cfg.Projects["work/app"].Accounts, []string{"work"}; !slices.Equal(got, want) {
		t.Errorf("work/app accounts = %q, want %q", got, want)
	}
	if got, want := cfg.Projects["me/app"].Accounts, []string{"claude"}; !slices.Equal(got, want) {
		t.Errorf("me/app accounts = %q, want %q", got, want)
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
		{"unknown key still fails", "[filter]\ngithub = \"x\"\ngitlab = \"y\"\n", tracker.Filter{}, tracker.Filter{}, "unknown key filter.gitlab"},
		{"jira", "[filter]\njira = \"component = api\"\n" + projects, tracker.Filter{Jira: "component = api"}, tracker.Filter{Jira: "component = api"}, ""},
		{"blank jira", "[filter]\njira = \" \"\n", tracker.Filter{}, tracker.Filter{}, "filter.jira: a blank query"},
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
		{"stale_after", "[dispatch]\nmax = 3\nstale_after = \"30m\"\n" + proj, ""},
		{"stale_after zero", "[dispatch]\nmax = 3\nstale_after = \"0s\"\n" + proj, "dispatch.stale_after \"0s\": want a positive duration"},
		{"stale_after unreadable", "[dispatch]\nmax = 3\nstale_after = \"soon\"\n" + proj, "dispatch.stale_after \"soon\": want a positive duration"},
		{"max_in_review zero", "[dispatch]\nmax = 3\nmax_in_review = 0\n" + proj, "dispatch.max_in_review: want 1 or more"},
		{"no global cap", proj, "dispatch.max is required"},
		{"global cap zero", "[dispatch]\nmax = 0\n" + proj, "dispatch.max: want 1 or more"},
		{"no tier is fine", "[dispatch]\nmax = 3\n[projects.\"a/b\".dispatch]\nmax = 2\n", ""},
		{"unknown tier", "[dispatch]\nmax = 3\n[projects.\"a/b\".dispatch]\ntier = \"nope\"\nmax = 2\n", `tier "nope": not a tier`},
		{"no project cap", "[dispatch]\nmax = 3\n[projects.\"a/b\".dispatch]\ntier = \"" + tier + "\"\n", "max: required"},
		{"unknown key", "[dispatch]\nmax = 3\nbogus = 1\n" + proj, "unknown key dispatch.bogus"},
		{"unknown project key", "[dispatch]\nmax = 3\n" + proj + "bogus = 1\n", "unknown key projects.\"a/b\".dispatch.bogus"},
		{"linear without a command", "[linear.acme]\n", "linear.\"acme\".api_key_command is not set"},
		{"linear empty command", "[linear.acme]\napi_key_command = [\"\"]\n", "api_key_command is not set"},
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

func TestLoadDispatchBatchMax(t *testing.T) {
	t.Parallel()
	proj := "[projects.\"a/b\".dispatch]\nmax = 2\n"
	two, five := 2, 5
	for _, tt := range []struct {
		name, toml string
		want       *int
		wantErr    string
	}{
		{"unset", "[dispatch]\nmax = 3\n" + proj, nil, ""},
		{"minimum valid", "[dispatch]\nmax = 3\nbatch_max = 2\n" + proj, &two, ""},
		{"valid", "[dispatch]\nmax = 3\nbatch_max = 5\n" + proj, &five, ""},
		{"one", "[dispatch]\nmax = 3\nbatch_max = 1\n" + proj, nil, "dispatch.batch_max: want 2 or more"},
		{"zero", "[dispatch]\nmax = 3\nbatch_max = 0\n" + proj, nil, "dispatch.batch_max: want 2 or more"},
		{"negative", "[dispatch]\nmax = 3\nbatch_max = -1\n" + proj, nil, "dispatch.batch_max: want 2 or more"},
	} {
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
			if got := cfg.Dispatch.BatchMax; (got == nil) != (tt.want == nil) || (got != nil && *got != *tt.want) {
				t.Fatalf("BatchMax = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestLoadDispatchSoloLabel(t *testing.T) {
	t.Parallel()
	proj := "[projects.\"a/b\".dispatch]\nmax = 2\n"
	for _, tt := range []struct {
		name, toml string
		want       string
		wantErr    string
	}{
		{"default when unset", "[dispatch]\nmax = 3\n" + proj, DefaultSoloLabel, ""},
		{"default without dispatch table", "", DefaultSoloLabel, ""},
		{"custom", "[dispatch]\nmax = 3\nsolo_label = \"solo\"\n" + proj, "solo", ""},
		{"empty turns it off", "[dispatch]\nmax = 3\nsolo_label = \"\"\n" + proj, "", ""},
		{"comma rejected", "[dispatch]\nmax = 3\nsolo_label = \"a,b\"\n" + proj, "", "dispatch.solo_label"},
		{"untrimmed rejected", "[dispatch]\nmax = 3\nsolo_label = \" no-batch\"\n" + proj, "", "dispatch.solo_label"},
		{"triage state label rejected", "[dispatch]\nmax = 3\nsolo_label = \"ready-for-agent\"\n" + proj, "", "dispatch.solo_label"},
	} {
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
			if got := cfg.Dispatch.Solo(); got != tt.want {
				t.Fatalf("Solo() = %q, want %q", got, tt.want)
			}
		})
	}
	if DefaultSoloLabel != "no-batch" {
		t.Errorf("DefaultSoloLabel = %q, want no-batch", DefaultSoloLabel)
	}
}

func TestLoadProjectDispatchBatch(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name, toml string
		want       bool
	}{
		{"unset defaults to true", "[dispatch]\nmax = 3\n[projects.\"a/b\".dispatch]\nmax = 2\n", true},
		{"explicit true", "[dispatch]\nmax = 3\n[projects.\"a/b\".dispatch]\nmax = 2\nbatch = true\n", true},
		{"explicit false", "[dispatch]\nmax = 3\n[projects.\"a/b\".dispatch]\nmax = 2\nbatch = false\n", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			cfg, err := Load(Options{Home: "/home/u", Config: write(t, tt.toml)})
			if err != nil {
				t.Fatalf("Load: %v", err)
			}
			if got := cfg.Projects["a/b"].Dispatch.Batches(); got != tt.want {
				t.Fatalf("Batches() = %v, want %v", got, tt.want)
			}
		})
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

func firstTier(t *testing.T) string {
	t.Helper()
	tiers, err := skills.Tiers()
	if err != nil || len(tiers) == 0 {
		t.Fatalf("tiers: %v, %v", tiers, err)
	}
	return tiers[0]
}

func TestLoadBackoff(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name, toml, wantErr string
		base, max           time.Duration
	}{
		{"defaults", "", "", 5 * time.Minute, 2 * time.Hour},
		{"cap", "[backoff]\nmax = \"1h\"\n", "", 5 * time.Minute, time.Hour},
		{"tick and cap", "[backoff]\ntick = \"10m\"\nmax = \"30m\"\n", "", 10 * time.Minute, 30 * time.Minute},
		{"not a duration", "[backoff]\nmax = \"soon\"\n", "backoff.max", 0, 0},
		{"not positive", "[backoff]\ntick = \"0s\"\n", "backoff.tick", 0, 0},
		{"cap under tick", "[backoff]\ntick = \"10m\"\nmax = \"5m\"\n", "backoff.max: want at least tick", 0, 0},
		{"unknown key", "[backoff]\nmin = \"1m\"\n", "unknown key backoff.min", 0, 0},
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
			if base, max := cfg.Backoff.Durations(); base != tt.base || max != tt.max {
				t.Errorf("durations = %v, %v; want %v, %v", base, max, tt.base, tt.max)
			}
		})
	}
}

func TestLoadGitHubBudgetFloor(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name, toml string
		want       int
		wantErr    string
	}{
		{"default", "", 10, ""},
		{"set", "[github]\nbudget_floor = 25\n", 25, ""},
		{"off", "[github]\nbudget_floor = 0\n", 0, ""},
		{"over 100", "[github]\nbudget_floor = 101\n", 0, "github.budget_floor"},
		{"negative", "[github]\nbudget_floor = -1\n", 0, "github.budget_floor"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			cfg, err := Load(Options{Home: "/home/u", Config: write(t, tt.toml)})
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("err = %v, want %q", err, tt.wantErr)
				}
				return
			}
			if err != nil || cfg.GitHub.Floor() != tt.want {
				t.Fatalf("floor = %d, %v; want %d", cfg.GitHub.Floor(), err, tt.want)
			}
		})
	}
}

func TestLoadQuotaPaceMargin(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name, toml string
		want       float64
		wantErr    string
	}{
		{"default is neutral", "", 0, ""},
		{"set", "[quota]\npace_margin = 0.05\n", 0.05, ""},
		{"over 1", "[quota]\npace_margin = 1.5\n", 0, "quota.pace_margin"},
		{"negative", "[quota]\npace_margin = -0.1\n", 0, "quota.pace_margin"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			cfg, err := Load(Options{Home: "/home/u", Config: write(t, tt.toml)})
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("err = %v, want %q", err, tt.wantErr)
				}
				return
			}
			if err != nil || cfg.Quota.PaceMargin != tt.want {
				t.Fatalf("margin = %v, %v; want %v", cfg.Quota.PaceMargin, err, tt.want)
			}
		})
	}
}

func TestLoadQuotaGrace(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name, toml string
		want       float64
		wantErr    string
	}{
		{"default", "", quota.DefaultGrace, ""},
		{"default beside another key", "[quota]\npace_margin = 0.1\n", quota.DefaultGrace, ""},
		{"set", "[quota]\ngrace = 0.2\n", 0.2, ""},
		{"off", "[quota]\ngrace = 0\n", 0, ""},
		{"over 1", "[quota]\ngrace = 1.5\n", 0, "quota.grace"},
		{"negative", "[quota]\ngrace = -0.1\n", 0, "quota.grace"},
		{"nan", "[quota]\ngrace = nan\n", 0, "quota.grace"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			cfg, err := Load(Options{Home: "/home/u", Config: write(t, tt.toml)})
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("err = %v, want %q", err, tt.wantErr)
				}
				return
			}
			if err != nil || cfg.Quota.Grace != tt.want {
				t.Fatalf("grace = %v, %v; want %v", cfg.Quota.Grace, err, tt.want)
			}
		})
	}
}

func TestLoadAccountUsageCommand(t *testing.T) {
	t.Parallel()
	cfg, err := Load(Options{Home: "/home/u", Config: write(t, `
[account.claude]
usage_command = ["claude-usage"]

[account.work]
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
	for _, tt := range []struct {
		name, toml, want string
	}{
		{"empty usage_command", "[account.claude]\nusage_command = []\n", "usage_command"},
		{"empty program", "[account.claude]\nusage_command = [\"\", \"--flag\"]\n", "usage_command"},
		{"unknown key", "[account.claude]\nextra = 1\n", "unknown key account.claude.extra"},
		{"both commands", "[account.claude]\nusage_command = [\"a\"]\ntoken_command = [\"b\"]\n", "usage_command and token_command"},
		{"empty token_command", "[account.claude]\ntoken_command = []\n", "token_command"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if _, err := Load(Options{Home: "/home/u", Config: write(t, tt.toml)}); err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("Load error = %v, want %q", err, tt.want)
			}
		})
	}
}

func TestResolveAccountKinds(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name    string
		toml    string
		kinds   map[string]string
		wantErr []string
	}{
		{
			name:  "claude account accepted",
			toml:  "[account.work]\nusage_command = [\"claude-usage\"]\n",
			kinds: map[string]string{"work": "claude", "gem": "antigravity"},
		},
		{
			name:    "antigravity account refused",
			toml:    "[account.gem]\nusage_command = [\"fetch\"]\n",
			kinds:   map[string]string{"work": "claude", "gem": "antigravity"},
			wantErr: []string{"usage_command", "gem", "antigravity"},
		},
		{
			name:    "omp account refused",
			toml:    "[account.glm]\nusage_command = [\"fetch\"]\n",
			kinds:   map[string]string{"glm": "omp"},
			wantErr: []string{"usage_command", "glm", "omp"},
		},
		{
			name:    "token_command on an antigravity account refused",
			toml:    "[account.gem]\ntoken_command = [\"fetch\"]\n",
			kinds:   map[string]string{"gem": "antigravity"},
			wantErr: []string{"token_command", "gem", "antigravity"},
		},
		{
			name:    "unknown account refused when kinds are reported",
			toml:    "[account.ghost]\nusage_command = [\"fetch\"]\n",
			kinds:   map[string]string{"claude": "claude"},
			wantErr: []string{`account."ghost"`, "no harness draws on account", `"ghost"`},
		},
		{
			name:  "older worklog with no kinds tolerated",
			toml:  "[account.claude]\nusage_command = [\"claude-usage\"]\n",
			kinds: nil,
		},
		{
			name:  "empty account table without usage_command tolerated on non-claude",
			toml:  "[account.gem]\n",
			kinds: map[string]string{"gem": "antigravity"},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			cfg, err := Load(Options{Home: "/home/u", Config: write(t, tt.toml)})
			if err != nil {
				t.Fatalf("Load: %v", err)
			}
			err = cfg.ResolveAccountKinds(tt.kinds)
			if len(tt.wantErr) == 0 {
				if err != nil {
					t.Fatalf("ResolveAccountKinds: %v", err)
				}
				return
			}
			if err == nil {
				t.Fatal("ResolveAccountKinds succeeded, want error")
			}
			for _, w := range tt.wantErr {
				if !strings.Contains(err.Error(), w) {
					t.Errorf("error %q lacks %q", err, w)
				}
			}
		})
	}
}
