package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/dashboard"
	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
	"github.com/firefly-engineering/quartermaster/worklog/internal/viewmodel"
)

func runDashboard(t *testing.T, d Deps, in string) DashboardOutput {
	t.Helper()
	var buf bytes.Buffer
	if err := RunVerb(context.Background(), All(d), "dashboard", []byte(in), &buf); err != nil {
		t.Fatal(err)
	}
	var out DashboardOutput
	if err := json.Unmarshal(buf.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func results(o DashboardOutput) []string {
	var r []string
	for _, f := range o.Files {
		r = append(r, f.Result)
	}
	return r
}

func TestDashboardWritesBothFilesThenChangesNothing(t *testing.T) {
	t.Parallel()
	d := newDeps(t, time.Date(2026, 12, 19, 9, 0, 0, 0, time.UTC), nil, true)
	vault := filepath.Join(d.Config.Vault.Repo, d.Config.Vault.Dir)

	first := runDashboard(t, d, "")
	if got := results(first); !slices.Equal(got, []string{DashboardWritten, DashboardWritten, DashboardWritten, DashboardWritten}) || !first.Committed {
		t.Fatalf("first run: %+v", first)
	}
	for name, want := range map[string][]byte{
		dashboard.BaseFile: dashboard.Base(d.Config), dashboard.PageFile: dashboard.Page(), dashboard.SnippetFile: dashboard.Snippet()} {
		if got, err := os.ReadFile(filepath.Join(vault, name)); err != nil || !bytes.Equal(got, want) {
			t.Errorf("%s: %q %v", name, got, err)
		}
	}
	second := runDashboard(t, d, "")
	if got := results(second); !slices.Equal(got, []string{DashboardUnchanged, DashboardUnchanged, DashboardUnchanged, DashboardUnchanged}) || second.Committed {
		t.Errorf("second run: %+v", second)
	}
}

func TestDashboardKeepsAnEditedFileUnlessForced(t *testing.T) {
	t.Parallel()
	d := newDeps(t, time.Date(2026, 12, 19, 9, 0, 0, 0, time.UTC), map[string]string{
		dashboard.PageFile: "# my layout\n"}, true)
	vault := filepath.Join(d.Config.Vault.Repo, d.Config.Vault.Dir)

	out := runDashboard(t, d, "")
	if got := results(out); !slices.Equal(got, []string{DashboardWritten, DashboardKept, DashboardWritten, DashboardWritten}) {
		t.Fatalf("without force: %+v", out)
	}
	if b, _ := os.ReadFile(filepath.Join(vault, dashboard.PageFile)); string(b) != "# my layout\n" {
		t.Errorf("the edited page was rewritten: %q", b)
	}
	out = runDashboard(t, d, `{"force":true}`)
	if got := results(out); !slices.Equal(got, []string{DashboardUnchanged, DashboardWritten, DashboardUnchanged, DashboardUnchanged}) {
		t.Fatalf("with force: %+v", out)
	}
	if b, _ := os.ReadFile(filepath.Join(vault, dashboard.PageFile)); !bytes.Equal(b, dashboard.Page()) {
		t.Errorf("the page was not replaced: %q", b)
	}
}

func TestDashboardLivesBesideTheNotesAndTheRecords(t *testing.T) {
	t.Parallel()
	d := newDeps(t, time.Date(2026, 12, 19, 9, 0, 0, 0, time.UTC), nil, false)
	out := runDashboard(t, d, "")
	want := filepath.Join(d.Config.Vault.Repo, d.Config.Vault.Dir, dashboard.BaseFile)
	if out.Files[0].Path != want {
		t.Errorf("path %q, want %q", out.Files[0].Path, want)
	}
	// The records' directory is `items/` under the same root, which is what the base's
	// `file.inFolder("items")` is relative to.
	st := record.Store{Engine: d.engine()}
	if got, want := filepath.Dir(filepath.Dir(st.Path("x"))), filepath.Dir(out.Files[0].Path); got != want {
		t.Errorf("records live under %q, the dashboard in %q", got, want)
	}
}

// The base, the page and the snippet land in one jj change, the snippet in a folder the
// vault did not have.
func TestDashboardWritesBaseAndPageAndSnippetInOneCommit(t *testing.T) {
	t.Parallel()
	d := newDeps(t, time.Date(2026, 12, 19, 9, 0, 0, 0, time.UTC), nil, true)
	runDashboard(t, d, "")
	_, changed := d.lastCommit(t)
	files := strings.Join(changed, "\n")
	for _, want := range []string{"Work items.base", "Dashboard.md", ".obsidian/snippets/quartermaster-dashboard.css", "Projects.md"} {
		if !strings.Contains(files, want) {
			t.Errorf("the commit lacks %s:\n%s", want, files)
		}
	}
	log := d.log(t)
	if n := strings.Count(log, "dashboard: write the dashboard"); n != 1 {
		t.Errorf("%d dashboard changes, want one:\n%s", n, log)
	}
}

// bosun's pulse is between the page's markers: a rerun does not count it as an edit.
func TestDashboardKeepsThePulseBlock(t *testing.T) {
	t.Parallel()
	page := strings.Replace(string(dashboard.Page()), dashboard.PulseStart+dashboard.PulseEnd,
		dashboard.PulseStart+"\n> [!tip] AFK ok\n"+dashboard.PulseEnd, 1)
	d := newDeps(t, time.Date(2026, 12, 19, 9, 0, 0, 0, time.UTC), map[string]string{dashboard.PageFile: page}, true)
	out := runDashboard(t, d, "")
	if got := results(out); got[1] != DashboardUnchanged {
		t.Errorf("the page with a pulse is %v, want unchanged", got)
	}
	runDashboard(t, d, `{"force":true}`)
	vault := filepath.Join(d.Config.Vault.Repo, d.Config.Vault.Dir)
	if b, _ := os.ReadFile(filepath.Join(vault, dashboard.PageFile)); string(b) != page {
		t.Errorf("force dropped the pulse:\n%s", b)
	}
}

func runPulse(t *testing.T, d Deps, in string) PulseOutput {
	t.Helper()
	var buf bytes.Buffer
	if err := RunVerb(context.Background(), All(d), "pulse", []byte(in), &buf); err != nil {
		t.Fatal(err)
	}
	var out PulseOutput
	if err := json.Unmarshal(buf.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func pulseOf(t *testing.T, d Deps) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(d.Config.Vault.Repo, d.Config.Vault.Dir, dashboard.PageFile))
	if err != nil {
		t.Fatal(err)
	}
	s := string(b)
	i := strings.Index(s, dashboard.PulseStart)
	j := strings.Index(s, dashboard.PulseEnd)
	if i < 0 || j < i {
		t.Fatalf("no pulse in:\n%s", s)
	}
	return s[i+len(dashboard.PulseStart) : j]
}

// The pulse is the one block of the page that changes, once, and a later pulse that says the
// same commits nothing; a regeneration of the dashboard keeps it.
func TestPulseWritesTheBlockOnceAndCommitsNothingUnchanged(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC)
	d := newDeps(t, now, nil, true)
	runDashboard(t, d, "")
	st := record.Store{Engine: d.engine()}
	mk := func(id string, r *record.Record) {
		t.Helper()
		if _, err := st.Create(context.Background(), "2026-12-20", "test", r); err != nil {
			t.Fatal(err)
		}
	}
	mk("decide", &record.Record{ID: "decide", State: note.Todo, Kind: record.KindDecision, Title: "pick one", Tier: "design"})
	mk("triage", &record.Record{ID: "triage", State: note.Todo, Kind: record.KindTriage, Title: "place it"})
	const in = `{"cap":3,"budgets":[{"account":"work","windows":[{"name":"5h","used":0.4,"elapsed":0.5,"reset":"2026-12-20T12:00:00Z"}]}]}`

	first := runPulse(t, d, in)
	if first.Result != PulseWritten || !first.Committed || first.Verdict != viewmodel.VerdictDesign {
		t.Fatalf("first pulse: %+v", first)
	}
	block := pulseOf(t, d)
	for _, want := range []string{"[!danger] design session", "0/3 agents running", "1 quick · 1 deep", "<svg ", "work 5h: 40% used of 50% elapsed"} {
		if !strings.Contains(block, want) {
			t.Errorf("the pulse lacks %q:\n%s", want, block)
		}
	}
	changes := func() int {
		return strings.Count(d.log(t), "pulse:")
	}
	if n := changes(); n != 1 {
		t.Fatalf("%d pulse changes, want 1", n)
	}

	d.Now = func() time.Time { return now.Add(7 * time.Minute) }
	second := runPulse(t, d, in)
	if second.Result != PulseUnchanged || second.Committed {
		t.Errorf("second pulse: %+v", second)
	}
	if n := changes(); n != 1 || pulseOf(t, d) != block {
		t.Errorf("an unchanged pulse moved the vault: %d changes", n)
	}
	if got := results(runDashboard(t, d, "")); got[1] != DashboardUnchanged || pulseOf(t, d) != block {
		t.Errorf("the dashboard after a pulse: %v\n%s", got, pulseOf(t, d))
	}
}

// A page the developer laid out with no markers is not the pulse's to write.
func TestPulseKeepsAPageWithNoMarkers(t *testing.T) {
	t.Parallel()
	d := newDeps(t, time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC), map[string]string{dashboard.PageFile: "# my layout\n"}, true)
	out := runPulse(t, d, `{}`)
	if out.Result != PulseKept || out.Committed {
		t.Errorf("pulse = %+v", out)
	}
	if b, _ := os.ReadFile(filepath.Join(d.Config.Vault.Repo, d.Config.Vault.Dir, dashboard.PageFile)); string(b) != "# my layout\n" {
		t.Errorf("the page was rewritten: %q", b)
	}
}

// With no dashboard yet, the pulse makes the page, which the dashboard then leaves alone.
func TestPulseCreatesThePageWhenThereIsNone(t *testing.T) {
	t.Parallel()
	d := newDeps(t, time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC), nil, true)
	if out := runPulse(t, d, `{}`); out.Result != PulseWritten || out.Verdict != viewmodel.VerdictAFK {
		t.Fatalf("pulse = %+v", out)
	}
	if got := results(runDashboard(t, d, "")); got[1] != DashboardUnchanged {
		t.Errorf("the dashboard after a pulse: %v", got)
	}
}

// Projects.md lists the config's projects and every record's repo, ticked, and a regeneration,
// forced or not, adds a new project without flipping the developer's choice.
func TestDashboardProjectsFileKeepsChoicesEvenForced(t *testing.T) {
	t.Parallel()
	d := newDeps(t, time.Date(2026, 12, 19, 9, 0, 0, 0, time.UTC), map[string]string{
		"items/a.md": "---\nstate: TODO\nkind: issue\ntitle: A\nrepo: rec/only\n---\n"}, true)
	d.Config.Projects.Repos = map[string]config.Project{"cfg/one": {}, "cfg/two": {}}
	vault := filepath.Join(d.Config.Vault.Repo, d.Config.Vault.Dir)

	runDashboard(t, d, "")
	b, _ := os.ReadFile(filepath.Join(vault, dashboard.ProjectsFile))
	if !strings.HasPrefix(string(b), "---\ncfg/one: true\ncfg/two: true\nrec/only: true\n---\n") {
		t.Fatalf("Projects.md:\n%s", b)
	}
	edited := strings.Replace(string(b), "cfg/two: true", "cfg/two: false", 1)
	if err := os.WriteFile(filepath.Join(vault, dashboard.ProjectsFile), []byte(edited), 0o644); err != nil {
		t.Fatal(err)
	}
	d.Config.Projects.Repos["cfg/three"] = config.Project{}
	out := runDashboard(t, d, `{"force":true}`)
	if got := results(out)[3]; got != DashboardWritten {
		t.Errorf("Projects.md is %s", got)
	}
	b, _ = os.ReadFile(filepath.Join(vault, dashboard.ProjectsFile))
	want := strings.Replace(edited, "---\n# Projects", "cfg/three: true\n---\n# Projects", 1)
	if string(b) != want {
		t.Errorf("Projects.md:\n%s\nwant\n%s", b, want)
	}
	if again := runDashboard(t, d, ""); results(again)[3] != DashboardUnchanged {
		t.Errorf("a third run: %v", results(again))
	}
}

// Work items.base carries the config's model ranking so a record that ran on a model above its
// tier's minimum is marked in the model column.
func TestDashboardMarksModelAboveTierMinimum(t *testing.T) {
	t.Parallel()
	d := newDeps(t, time.Date(2026, 12, 19, 9, 0, 0, 0, time.UTC), nil, true)
	d.Config.Models = []config.Model{
		{Name: "gemini-carbon", Channels: []config.Channel{{Harness: "claude"}}},
		{Name: "opus-high", Channels: []config.Channel{{Harness: "claude"}}},
	}
	d.Config.TierMinimum = map[string]string{
		config.DefaultTier:     "opus-high",
		"basic-implementation": "gemini-carbon",
	}
	vault := filepath.Join(d.Config.Vault.Repo, d.Config.Vault.Dir)

	out := runDashboard(t, d, "")
	if got := results(out)[0]; got != DashboardWritten {
		t.Fatalf("first run: %+v", out)
	}
	got, err := os.ReadFile(filepath.Join(vault, dashboard.BaseFile))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, dashboard.Base(d.Config)) {
		t.Errorf("Work items.base does not match dashboard.Base(d.Config):\n%s", got)
	}
	if !strings.Contains(string(got), dashboard.AboveMark) || !strings.Contains(string(got), `"opus-high"`) {
		t.Errorf("Work items.base does not mark opus-high above basic-implementation:\n%s", got)
	}
	if second := runDashboard(t, d, ""); results(second)[0] != DashboardUnchanged {
		t.Errorf("second run: %+v", second)
	}
}

// A base the view cannot be placed in leaves the page without its embed.
func TestDashboardNeverEmbedsAMissingView(t *testing.T) {
	t.Parallel()
	old := strings.Replace(string(dashboard.Page()), "\n## Waiting on you\n\n![[Work items.base#Waiting on you]]\n", "", 1)
	d := newDeps(t, time.Date(2026, 12, 19, 9, 0, 0, 0, time.UTC), map[string]string{
		dashboard.PageFile: old, dashboard.BaseFile: "views: 3\n"}, true)
	if got := results(runDashboard(t, d, "")); got[0] != DashboardKept || got[1] != DashboardKept {
		t.Errorf("results: %v", got)
	}
}

// A refresh brings the dashboard an older worklog wrote up to date, says what it keeps of the
// developer's, and makes no dashboard where there is none.
func TestRefreshKeepsTheDashboard(t *testing.T) {
	t.Parallel()
	d := newDeps(t, time.Date(2026, 12, 19, 9, 0, 0, 0, time.UTC), map[string]string{dashboard.SnippetFile: "mine {}\n"}, true)
	vault := filepath.Join(d.Config.Vault.Repo, d.Config.Vault.Dir)
	warnings := d.keepDashboard(t.Context(), fixtureDate)
	if len(warnings) != 1 || !strings.HasPrefix(warnings[0], dashboard.SnippetFile+" keeps the developer's snippet") {
		t.Errorf("warnings %q", warnings)
	}
	if _, err := os.Stat(filepath.Join(vault, dashboard.BaseFile)); !os.IsNotExist(err) {
		t.Errorf("a refresh made a base: %v", err)
	}
	runDashboard(t, d, "")
	if warnings = d.keepDashboard(t.Context(), fixtureDate); len(warnings) != 0 {
		t.Errorf("warnings after the command: %q", warnings)
	}
	log, d0 := d.log(t), d.Config
	d.Config.Models = []config.Model{{Name: "a"}, {Name: "b"}}
	d.Config.TierMinimum = map[string]string{config.DefaultTier: "a"}
	if warnings = d.keepDashboard(t.Context(), fixtureDate); len(warnings) != 0 {
		t.Errorf("warnings: %q", warnings)
	}
	if b, _ := os.ReadFile(filepath.Join(vault, dashboard.BaseFile)); !bytes.Equal(b, dashboard.Base(d.Config)) {
		t.Errorf("the base was not regenerated:\n%s", b)
	}
	// The config goes back to what it was: its formula is no older worklog's.
	d.Config.Models, d.Config.TierMinimum = d0.Models, d0.TierMinimum
	if warnings = d.keepDashboard(t.Context(), fixtureDate); len(warnings) != 0 {
		t.Errorf("warnings: %q", warnings)
	}
	if b, _ := os.ReadFile(filepath.Join(vault, dashboard.BaseFile)); !bytes.Equal(b, dashboard.Base(d.Config)) {
		t.Errorf("the base keeps the other config's formula:\n%s", b)
	}
	if d.log(t) == log {
		t.Error("the regeneration was not committed")
	}
}
