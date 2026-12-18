package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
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
