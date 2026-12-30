package tools

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/dashboard"
	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
)

func runProfile(t *testing.T, d Deps, in string) ProfileOutput {
	t.Helper()
	var buf strings.Builder
	if err := RunVerb(t.Context(), All(d), "profile", []byte(in), &buf); err != nil {
		t.Fatal(err)
	}
	var out ProfileOutput
	if err := json.Unmarshal([]byte(buf.String()), &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func profileDeps(t *testing.T) Deps {
	t.Helper()
	d := surfaceDeps(t)
	d.Config.Profile = map[string]config.Profile{"work": {Projects: []string{"acme/*"}}}
	return d
}

// A read writes nothing; a choice is in Projects.md, in what the next read and both surfaces say, and
// leaves the projects' switches alone.
func TestProfileChoice(t *testing.T) {
	t.Parallel()
	d := profileDeps(t)
	runActive(t, d, `{"known":["acme/web"]}`)
	runPulse(t, d, `{"cap":3}`)
	before := readProjects(t, d)
	if out := runProfile(t, d, `{}`); out.Profile != "none" || len(out.Projects) != 0 || !slices.Equal(out.Choices, []string{"work", "none", "off"}) || out.Committed {
		t.Errorf("at first: %+v", out)
	}
	if after := readProjects(t, d); after != before {
		t.Errorf("a read wrote:\n%s", after)
	}

	if out := runProfile(t, d, `{"set":"work"}`); out.Profile != "work" || !out.Committed {
		t.Errorf("chosen: %+v", out)
	}
	if out := runProfile(t, d, `{}`); out.Profile != "work" || !slices.Equal(out.Projects, []string{"acme/*"}) {
		t.Errorf("read back: %+v", out)
	}
	if out := runActive(t, d, `{}`); len(out.Inactive) != 0 || len(out.Added) != 0 {
		t.Errorf("the projects changed: %+v", out)
	}
	if p := modelOf(t, d).Profile; p.InForce != "work" {
		t.Errorf("the view model has %+v", p)
	}
	if page := vaultFiles(t, d)[dashboard.PageFile]; !strings.Contains(page, "> **Profile** work, its projects go first") {
		t.Errorf("page:\n%s", page)
	}
	if out := runProfile(t, d, `{"set":"work"}`); out.Committed {
		t.Errorf("the same choice again: %+v", out)
	}
	if err := RunVerb(t.Context(), All(d), "profile", []byte(`{"set":"play"}`), &strings.Builder{}); err == nil || !strings.Contains(err.Error(), "work, none, off") {
		t.Errorf("an unknown profile: %v", err)
	}

	d.Config.Profile = nil // the config no longer has it
	if out := runProfile(t, d, `{}`); out.Profile != "none" || out.Unknown != "work" || !slices.Equal(out.Choices, []string{"none", "off"}) {
		t.Errorf("unknown: %+v", out)
	}
}

// A property that is no text fails a read, both surfaces say so, and a choice repairs it.
func TestProfileThatIsNoText(t *testing.T) {
	t.Parallel()
	d := profileDeps(t)
	vault, err := d.vault()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(vault, dashboard.ProjectsFile), []byte("---\nacme/api: false\nprofile:\n  - work\n---\nmine\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := RunVerb(t.Context(), All(d), "profile", []byte(`{}`), &strings.Builder{}); err == nil {
		t.Error("read a list")
	}
	runPulse(t, d, `{"cap":3}`)
	if page := vaultFiles(t, d)[dashboard.PageFile]; !strings.Contains(page, "> **Profile** not readable in Projects.md") {
		t.Errorf("page:\n%s", page)
	}
	in, warnings, err := d.DashboardView()
	if err != nil || !in.ProfileUnread || len(warnings) != 1 {
		t.Errorf("unread %v, warnings %v, %v", in.ProfileUnread, warnings, err)
	}
	if out := runProfile(t, d, `{"set":"work"}`); out.Profile != "work" || !out.Committed {
		t.Errorf("chosen: %+v", out)
	}
	if got := readProjects(t, d); got != "---\nacme/api: false\nprofile: work\n---\nmine\n" {
		t.Errorf("file:\n%s", got)
	}
}

// Each link of the page's line, clicked, makes the choice it is labelled with, after a ▶'s checks.
func TestProfileLinks(t *testing.T) {
	t.Parallel()
	d := profileDeps(t)
	runPulse(t, d, `{"cap":3}`)
	vault, err := d.vault()
	if err != nil {
		t.Fatal(err)
	}
	for _, choice := range []string{"work", "off", "none"} {
		_, after, ok := strings.Cut(vaultFiles(t, d)[dashboard.PageFile], "["+choice+"](")
		uri, _, _ := strings.Cut(after, ")")
		_, item, _ := strings.Cut(uri, "&_item=")
		if !ok || !strings.HasPrefix(uri, "obsidian://") {
			t.Fatalf("%s is linked as %q", choice, uri)
		}
		if _, choice := record.CutChoice(item); choice != "" {
			t.Errorf("%q names a choice of a run", item)
		}
		said, err := d.Click(t.Context(), vault, fixtureDate, item)
		if err != nil || !strings.HasPrefix(said, "bosun's profile: "+choice) {
			t.Errorf("%s: %q, %v", choice, said, err)
		}
		if out := runProfile(t, d, `{}`); out.Profile != choice {
			t.Errorf("clicked %s, in force %+v", choice, out)
		}
	}
	for _, bad := range [][3]string{{t.TempDir(), fixtureDate, "profile_off"}, {vault, "today", "profile_off"}, {vault, fixtureDate, "profile_"}, {vault, fixtureDate, "profile_play"}} {
		if said, err := d.Click(t.Context(), bad[0], bad[1], bad[2]); err == nil {
			t.Errorf("%q: %s", bad, said)
		}
	}
	if out := runProfile(t, d, `{}`); out.Profile != "none" {
		t.Errorf("a refused click chose %+v", out)
	}
}

// With Obsidian's surface off, the choice is kept and its page is left alone.
func TestProfileWithObsidianOff(t *testing.T) {
	t.Parallel()
	d := profileDeps(t)
	runPulse(t, d, `{"cap":3}`)
	page := vaultFiles(t, d)[dashboard.PageFile]
	d.Config.Dashboard.Surfaces = []config.Surface{config.Terminal}
	runProfile(t, d, `{"set":"off"}`)
	if p := modelOf(t, d).Profile; !p.Off() || vaultFiles(t, d)[dashboard.PageFile] != page {
		t.Errorf("%+v, or the page changed", p)
	}
}
