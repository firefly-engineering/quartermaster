package config

import (
	"slices"
	"strings"
	"testing"
)

// The key says which surfaces are on: absent, both are, as before there was one; empty, neither is.
func TestSurfaces(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		body   string
		on     []Surface
		stated bool
	}{
		"no table":        {"[vault]\n", []Surface{Obsidian, Terminal}, false},
		"a table without": {"[dashboard]\n", []Surface{Obsidian, Terminal}, false},
		"both":            {"[dashboard]\nsurfaces = [\"terminal\", \"obsidian\"]\n", []Surface{Obsidian, Terminal}, true},
		"obsidian":        {"[dashboard]\nsurfaces = [\"obsidian\"]\n", []Surface{Obsidian}, true},
		"terminal":        {"[dashboard]\nsurfaces = [\"terminal\"]\n", []Surface{Terminal}, true},
		"empty":           {"[dashboard]\nsurfaces = []\n", nil, true},
	} {
		cfg, err := Load(Options{Home: home, Config: write(t, tc.body)})
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if got := cfg.Dashboard.Surfaces != nil; got != tc.stated || len(cfg.Warnings) != 0 {
			t.Errorf("%s: stated %v, want %v; warnings %q", name, got, tc.stated, cfg.Warnings)
		}
		for _, s := range Surfaces() {
			on, err := cfg.Shows(s), cfg.CheckSurface(s)
			if want := slices.Contains(tc.on, s); on != want || (err == nil) != want {
				t.Errorf("%s: %s is on %v, err %v, want on %v", name, s, on, err, want)
			}
			if err != nil && (!strings.Contains(err.Error(), string(s)) || !strings.Contains(err.Error(), "[dashboard] surfaces")) {
				t.Errorf("%s: the reason %q names no surface or no key", name, err)
			}
		}
	}
}

// With no key only the surfaces from before there was one are on, not whatever a config may name.
func TestNoKeyTurnsOnNothingNew(t *testing.T) {
	t.Parallel()
	if (Config{}).Shows("web") {
		t.Error("a surface that is not of the two is on with no key")
	}
	if got := Unstated(); !slices.Equal(got, []Surface{Obsidian, Terminal}) {
		t.Errorf("on with no key: %q", got)
	}
}

func TestSurfacesRefused(t *testing.T) {
	t.Parallel()
	for value, want := range map[string]string{
		`["obsidian", "web"]`:      `dashboard.surfaces: "web" is no surface: want one of ["obsidian" "terminal"]`,
		`["Terminal"]`:             `"Terminal" is no surface`,
		`["terminal", "terminal"]`: `dashboard.surfaces: "terminal" is listed twice`,
	} {
		_, err := Load(Options{Home: home, Config: write(t, "[dashboard]\nsurfaces = "+value+"\n")})
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, want %q", value, err, want)
		}
	}
}
