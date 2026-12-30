package config

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestTriageOptIn(t *testing.T) {
	t.Parallel()
	load := func(t *testing.T, src string) (Config, error) {
		t.Helper()
		path := filepath.Join(t.TempDir(), "bosun.toml")
		if err := os.WriteFile(path, []byte(src), 0o600); err != nil {
			t.Fatal(err)
		}
		return Load(Options{Home: "/home/x", Config: path})
	}
	cfg, err := load(t, `
[triage]
trusted_authors = ["ann", "helper[bot]"]
[dispatch]
max = 2
[projects."o/r"]
triage = true
[projects."o/r".dispatch]
max = 1
[projects."acme/*"]
triage = true
dispatch = { max = 1 }
[projects."o/off".dispatch]
max = 1
`)
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.Projects["o/r"].Triage || !cfg.Wildcards["acme"].Triage || cfg.Projects["o/off"].Triage ||
		!slices.Equal(cfg.Triage.TrustedAuthors, []string{"ann", "helper[bot]"}) {
		t.Errorf("config %+v", cfg)
	}
	for src, want := range map[string]string{
		"[projects.\"o/r\"]\ntriage = true\n":          "dispatch",
		"[triage]\ntrusted_authors = [\"\"]\n":         "trusted_authors",
		"[triage]\ntrusted_authors = [\"jira:acc\"]\n": "declare it in worklog.toml",
		"[triage]\nauthors = [\"ann\"]\n":              "unknown key",
	} {
		if _, err := load(t, src); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: %v, want %q", src, err, want)
		}
	}
}
