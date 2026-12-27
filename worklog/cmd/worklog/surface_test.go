package main

import (
	"bytes"
	"io/fs"
	"path/filepath"
	"strings"
	"testing"
)

// Each surface's command refuses with the reason when the config leaves the surface out, printing
// nothing and writing nothing; `worklog dash` before it looks at any terminal.
func TestSurfaceOffRefuses(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, on string
		args     []string
		want     string // "" is no refusal
	}{
		{"dash, terminal off", `["obsidian"]`, []string{"dash"}, "worklog dash: the terminal surface is off"},
		{"dash, both off", `[]`, []string{"dash"}, "worklog dash: the terminal surface is off"},
		{"dash, obsidian off", `["terminal"]`, []string{"dash"}, ""},
		{"dashboard, obsidian off", `["terminal"]`, []string{"dashboard"}, "the obsidian surface is off"},
		{"dashboard --force, obsidian off", `["terminal"]`, []string{"dashboard", "--force"}, "the obsidian surface is off"},
		{"dashboard, terminal off", `["obsidian"]`, []string{"dashboard"}, ""},
		{"active, both off", `[]`, []string{"note", "active"}, ""},
	} {
		h := testHost(t)
		h.terminal = func() (int, int, bool) {
			if tc.want != "" {
				t.Errorf("%s: asked for the terminal", tc.name)
			}
			return 0, 0, false
		}
		repo := dashVault(t)
		writeConfig(t, h, repo, "[dashboard]\nsurfaces = "+tc.on+"\n")
		var out, errb bytes.Buffer
		code := run(tc.args, &out, &errb, h)
		if tc.want == "" {
			if code != 0 || errb.Len() != 0 {
				t.Errorf("%s: code %d, stderr %q", tc.name, code, errb.String())
			}
			continue
		}
		if code != 1 || out.Len() != 0 || !strings.Contains(errb.String(), tc.want) || !strings.Contains(errb.String(), "[dashboard] surfaces") {
			t.Errorf("%s: code %d, stdout %q, stderr %q", tc.name, code, out.String(), errb.String())
		}
		_ = filepath.WalkDir(repo, func(p string, e fs.DirEntry, err error) error {
			if err != nil || !e.IsDir() {
				t.Errorf("%s: wrote %s (%v)", tc.name, p, err)
			}
			return nil
		})
	}
}

// `config check` says once, and passes, that a config which does not state its surfaces can; one that
// does, as an empty list, hears nothing.
func TestConfigCheckSurfacesNotice(t *testing.T) {
	t.Parallel()
	code, stderr := checkConfig(t, "[vault]\nrepo = \"/v\"\n")
	if code != 0 || strings.Count(stderr, "\n") != 1 || !strings.HasPrefix(stderr, "worklog config check: notice: ") ||
		!strings.Contains(stderr, `[dashboard] surfaces = ["obsidian", "terminal"]`) {
		t.Errorf("absent: code %d, stderr %q", code, stderr)
	}
	for _, on := range []string{`["obsidian", "terminal"]`, `["terminal"]`, `[]`} {
		if code, stderr := checkConfig(t, "[dashboard]\nsurfaces = "+on+"\n"); code != 0 || stderr != "" {
			t.Errorf("%s: code %d, stderr %q", on, code, stderr)
		}
	}
	if code, stderr := checkConfig(t, "[dashboard]\nsurfaces = [\"web\"]\n"); code != 1 || !strings.Contains(stderr, `"web" is no surface`) {
		t.Errorf("unknown: code %d, stderr %q", code, stderr)
	}
}
