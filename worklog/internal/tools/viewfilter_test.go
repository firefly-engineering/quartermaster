package tools

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/firefly-engineering/quartermaster/worklog/internal/dashboard"
	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
	"github.com/firefly-engineering/quartermaster/worklog/internal/viewmodel"
)

func runView(t *testing.T, d Deps, in string) ViewOutput {
	t.Helper()
	var buf strings.Builder
	if err := RunVerb(t.Context(), All(d), "view", []byte(in), &buf); err != nil {
		t.Fatal(err)
	}
	var out ViewOutput
	if err := json.Unmarshal([]byte(buf.String()), &out); err != nil {
		t.Fatal(err)
	}
	return out
}

// viewDeps has a waiting record inside the profile `work` and one outside it.
func viewDeps(t *testing.T) (d Deps, vault string) {
	t.Helper()
	d = profileDeps(t)
	vault, err := d.vault()
	if err != nil {
		t.Fatal(err)
	}
	for id, repo := range map[string]string{"in-1": "acme/web", "out-1": "me/garden"} {
		src := "---\nstate: WAITING\nkind: issue\nphase: question\nsummary: 'question: which?'\ntitle: " + id + "\nrepo: " + repo + "\n---\n"
		if err := os.WriteFile(filepath.Join(vault, record.Dir, id+".md"), []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return d, vault
}

func waitingIDs(m viewmodel.Model) (out []string) {
	for _, r := range m.Section(viewmodel.SectionWaiting).Rows {
		out = append(out, r.ID)
	}
	return out
}

// The filter and bosun's profile are apart, both surfaces have the filter, and attention has everything.
func TestViewChoice(t *testing.T) {
	t.Parallel()
	d, _ := viewDeps(t)
	runProfile(t, d, `{"set":"off"}`)
	runPulse(t, d, `{"cap":3}`)
	if out := runView(t, d, `{}`); out.View != "none" || len(out.Projects) != 0 || !slices.Equal(out.Choices, []string{"work", "none"}) || out.Committed {
		t.Errorf("at first: %+v", out)
	}
	if got := waitingIDs(modelOf(t, d)); !slices.Contains(got, "in-1") || !slices.Contains(got, "out-1") {
		t.Errorf("no filter: waiting %q", got)
	}

	if out := runView(t, d, `{"set":"work"}`); out.View != "work" || !slices.Equal(out.Projects, []string{"acme/*"}) || !out.Committed {
		t.Errorf("chosen: %+v", out)
	}
	m := modelOf(t, d)
	if got := waitingIDs(m); !slices.Contains(got, "in-1") || slices.Contains(got, "out-1") {
		t.Errorf("work: waiting %q", got)
	}
	line := "> **View** " + m.View.Pulse()
	if m.View.Hidden == 0 || !strings.Contains(line, "waiting on you hidden") {
		t.Errorf("hidden %d: %s", m.View.Hidden, line)
	}
	if page := vaultFiles(t, d)[dashboard.PageFile]; !strings.Contains(page, line) || !strings.Contains(page, "> **Profile** off") {
		t.Errorf("page, want %s:\n%s", line, page)
	}
	if out := runPulse(t, d, `{"cap":3}`); out.Result != PulseUnchanged {
		t.Errorf("the next pulse says otherwise: %+v", out)
	}
	if out := runProfile(t, d, `{}`); out.Profile != "off" {
		t.Errorf("the profile changed: %+v", out)
	}
	runProfile(t, d, `{"set":"none"}`)
	if out := runView(t, d, `{}`); out.View != "work" {
		t.Errorf("the profile changed the view: %+v", out)
	}
	var buf strings.Builder
	if err := RunVerb(t.Context(), All(d), "attention", []byte(`{}`), &buf); err != nil || !strings.Contains(buf.String(), `"out-1"`) {
		t.Errorf("attention: %v, %s", err, buf.String())
	}

	for _, bad := range []string{"off", "play"} {
		if err := RunVerb(t.Context(), All(d), "view", []byte(`{"set":"`+bad+`"}`), &strings.Builder{}); err == nil || !strings.Contains(err.Error(), "work, none") {
			t.Errorf("%s: %v", bad, err)
		}
	}
	d.Config.Profile = nil // the config no longer has it
	if out := runView(t, d, `{}`); out.View != "none" || out.Unknown != "work" {
		t.Errorf("unknown: %+v", out)
	}
	if got := waitingIDs(modelOf(t, d)); !slices.Contains(got, "out-1") {
		t.Errorf("an unknown filter hides: waiting %q", got)
	}
	runPulse(t, d, `{"cap":3}`)
	if page := vaultFiles(t, d)[dashboard.PageFile]; !strings.Contains(page, `> **View** none, every project shown: the config has no profile "work"`) {
		t.Errorf("page:\n%s", page)
	}
}

// A filter that is no text hides nothing, is said, and stops neither bosun's reads nor a new choice.
func TestViewThatIsNoText(t *testing.T) {
	t.Parallel()
	d, vault := viewDeps(t)
	if err := os.WriteFile(filepath.Join(vault, dashboard.ProjectsFile), []byte("---\nacme/api: false\nprofile: work\nview: [work]\n---\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if out := runProfile(t, d, `{}`); out.Profile != "work" {
		t.Errorf("profile: %+v", out)
	}
	if out := runActive(t, d, `{}`); !slices.Equal(out.Inactive, []string{"acme/api"}) {
		t.Errorf("active: %+v", out)
	}
	in, warnings, err := d.DashboardView()
	if err != nil || !in.ViewUnread || in.ProfileUnread || len(warnings) != 1 {
		t.Errorf("unread %v, warnings %v, %v", in.ViewUnread, warnings, err)
	}
	if got := waitingIDs(viewmodel.Of(in)); !slices.Contains(got, "out-1") {
		t.Errorf("waiting %q", got)
	}
	runPulse(t, d, `{"cap":3}`)
	if page := vaultFiles(t, d)[dashboard.PageFile]; !strings.Contains(page, "> **View** not readable in Projects.md") {
		t.Errorf("page:\n%s", page)
	}
	if out := runView(t, d, `{"set":"none"}`); out.View != "none" || !out.Committed {
		t.Errorf("chosen: %+v", out)
	}
}

// Each link of the page's line makes its choice, after a ▶'s checks.
func TestViewLinks(t *testing.T) {
	t.Parallel()
	d, vault := viewDeps(t)
	runPulse(t, d, `{"cap":3}`)
	for _, choice := range []string{"work", "none"} {
		_, line, _ := strings.Cut(vaultFiles(t, d)[dashboard.PageFile], "> **View** ")
		_, after, _ := strings.Cut(line, "["+choice+"](")
		uri, _, _ := strings.Cut(after, ")")
		_, item, _ := strings.Cut(uri, "&_item=")
		said, err := d.Click(t.Context(), vault, fixtureDate, item)
		if err != nil || !strings.HasPrefix(said, "the dashboard's view: "+choice) {
			t.Errorf("%s, linked as %q: %q, %v", choice, uri, said, err)
		}
		if out := runView(t, d, `{}`); out.View != choice {
			t.Errorf("clicked %s, in force %+v", choice, out)
		}
	}
	for _, bad := range [][3]string{{t.TempDir(), fixtureDate, "view_work"}, {vault, "today", "view_work"}, {vault, fixtureDate, "view_"}, {vault, fixtureDate, "view_off"}} {
		if said, err := d.Click(t.Context(), bad[0], bad[1], bad[2]); err == nil {
			t.Errorf("%q: %s", bad, said)
		}
	}
	if out := runView(t, d, `{}`); out.View != "none" {
		t.Errorf("a refused click chose %+v", out)
	}
}
