package config

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestProfiles(t *testing.T) {
	t.Parallel()
	load := func(toml string) (Config, error) {
		file := filepath.Join(t.TempDir(), "worklog.toml")
		if err := os.WriteFile(file, []byte(toml), 0o644); err != nil {
			t.Fatal(err)
		}
		return Load(Options{Home: "/home/u", Config: file})
	}
	cfg, err := load("[profile.work]\nprojects = [\"acme/*\", \"me/tool\"]\n[profile.home]\nprojects = [\"me/*\"]\n")
	if err != nil || len(cfg.Profile) != 2 || !slices.Equal(cfg.Profile["work"].Projects, []string{"acme/*", "me/tool"}) {
		t.Errorf("%+v, %v", cfg.Profile, err)
	}
	if cfg, err := load(""); err != nil || len(cfg.Profile) != 0 {
		t.Errorf("built in: %+v, %v", cfg.Profile, err)
	}
	for toml, want := range map[string]string{
		"[profile.off]\nprojects = [\"a/b\"]\n":   `"off" is a choice of its own`,
		"[profile.none]\nprojects = [\"a/b\"]\n":  `"none" is a choice of its own`,
		"[profile.Work]\nprojects = [\"a/b\"]\n":  "must match",
		"[profile.work]\n":                        "lists no projects",
		"[profile.work]\nprojects = [\"acme\"]\n": "want owner/repo or <owner>/*",
		"[profile.work]\nrepos = [\"a/b\"]\n":     "unknown key profile.work.repos",
	} {
		if _, err := load(toml); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: %v, want %q", toml, err, want)
		}
	}
}
