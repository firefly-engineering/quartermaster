package tools

import (
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/dashboard"
	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
)

// vaultFiles is the content of every file of d's vault, by its path in it.
func vaultFiles(t *testing.T, d Deps) map[string]string {
	t.Helper()
	root, err := d.vault()
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	err = filepath.WalkDir(root, func(p string, e fs.DirEntry, err error) error {
		if err != nil || e.IsDir() {
			return err
		}
		b, err := os.ReadFile(p)
		rel, _ := filepath.Rel(root, p)
		out[rel] = string(b)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// everyWriter runs each tool that writes the day's note, the dashboard or a record's run, on the
// vault of ritualDeps.
func everyWriter(t *testing.T, d Deps) {
	t.Helper()
	d.github(t, map[string]string{"acme/web#14": openIssue, "acme/web#12": openPR, "acme/web#20": openIssue})
	for _, call := range []struct{ verb, in string }{
		{"open", `{}`},
		{"item", `{"ref":"acme/web#20","title":"new","kind":"issue","prompt":{"to":"acme/web","text":"go"}}`},
		{"item", `{"id":"web-14","title":"changed"}`},
		{"batch", `{"id":"wave-1","repo":"acme/web","title":"Wave 1","tier":"design","prompt":"go","members":["web-20"]}`},
		{"action", `{"id":"press-it","text":"press it"}`},
		{"rituals", `{}`},
		{"pulse", `{"cap":3,"budgets":[{"account":"work"}]}`},
		{"refresh", `{}`},
		{"status", `{"label":"now","text":"working"}`},
		{"active", `{"known":["acme/new"]}`},
	} {
		var out strings.Builder
		if err := RunVerb(t.Context(), All(d), call.verb, []byte(call.in), &out); err != nil {
			t.Fatalf("%s: %v", call.verb, err)
		}
	}
}

// surfaceDeps is a vault with Shell commands set up and no journal of today, two records with no
// run and one due ritual whose action is a command.
func surfaceDeps(t *testing.T, on ...config.Surface) Deps {
	t.Helper()
	due := true
	d := ritualDeps(t, &due)
	d.StateDir = t.TempDir()
	d.Config.Dashboard.Surfaces = on
	root, _ := d.vault()
	if err := os.Remove(filepath.Join(root, fixtureDate+".md")); err != nil {
		t.Fatal(err)
	}
	for id, src := range refreshRecords(t) {
		src = strings.Replace(src, "run: "+runOf(id)+"\n", "", 1)
		if err := os.MkdirAll(filepath.Join(root, record.Dir), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, record.Dir, id+".md"), []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return d
}

// With only the terminal on, no tool writes a file, an embed or a link of Obsidian's, while
// Projects.md, the store's, and what the terminal shows of the pulse are kept.
func TestObsidianOffWritesNothingOfIts(t *testing.T) {
	t.Parallel()
	d := surfaceDeps(t, config.Terminal)
	everyWriter(t, d)

	files := vaultFiles(t, d)
	for _, rel := range []string{dashboard.BaseFile, dashboard.PageFile, dashboard.SnippetFile, dashboard.ManifestFile} {
		if _, ok := files[rel]; ok {
			t.Errorf("%s was written", rel)
		}
	}
	for rel, src := range files {
		if strings.Contains(src, "obsidian://") || strings.Contains(src, dashboard.BaseFile) || strings.Contains(src, "\nrun:") {
			t.Errorf("%s holds something of Obsidian's:\n%s", rel, src)
		}
	}
	if _, ok := files["items/ritual-gcloud.md"]; !ok || files[fixtureDate+".md"] == "" {
		t.Errorf("the ritual's record or the journal is missing: %v", slices.Sorted(maps.Keys(files)))
	}
	if got := files[dashboard.ProjectsFile]; !strings.Contains(got, "acme/new: true\n") || !strings.Contains(got, "acme/web: true\n") {
		t.Errorf("Projects.md:\n%s", got)
	}
	if p := modelOf(t, d).Pulse; p.Cap != 3 || len(p.Budgets) != 1 || p.At.IsZero() {
		t.Errorf("the pulse kept for the terminal: %+v", p)
	}
}

// The same tools with the key absent, and with obsidian listed, write all of it.
func TestObsidianOnWritesItsOwn(t *testing.T) {
	t.Parallel()
	for name, on := range map[string][]config.Surface{"absent": nil, "listed": {config.Obsidian}} {
		d := surfaceDeps(t, on...)
		runDashboard(t, d, "")
		everyWriter(t, d)
		files := vaultFiles(t, d)
		for _, id := range []string{"web-14", "login-stack", "web-20", "wave-1", "press-it", "ritual-gcloud"} {
			if d.rec(t, id).Run != runOf(id) {
				t.Errorf("%s: %s has no run", name, id)
			}
		}
		if !strings.HasSuffix(files[fixtureDate+".md"], sections) || !strings.Contains(files[dashboard.PageFile], "/3 agents") {
			t.Errorf("%s: journal:\n%s\npage:\n%s", name, files[fixtureDate+".md"], files[dashboard.PageFile])
		}
	}
}

// What asks for Obsidian's part alone is refused with the reason, and writes nothing, forced or not.
func TestObsidianOffRefusals(t *testing.T) {
	t.Parallel()
	d := surfaceDeps(t, config.Terminal)
	before := vaultFiles(t, d)
	for _, call := range []struct{ verb, in string }{
		{"dashboard", `{}`}, {"dashboard", `{"force":true}`}, {"sections", `{"date":"` + fixtureDate + `"}`},
	} {
		err := RunVerb(t.Context(), All(d), call.verb, []byte(call.in), &strings.Builder{})
		if err == nil || !strings.Contains(err.Error(), "the obsidian surface is off") {
			t.Errorf("%s %s: %v", call.verb, call.in, err)
		}
	}
	if after := vaultFiles(t, d); !maps.Equal(before, after) {
		t.Errorf("a refusal wrote: %v", after)
	}
}

// Turned off in a vault that has it, Obsidian's files stay to the byte, even those an upkeep would
// have regenerated, and so does the run of a record, a due ritual's too.
func TestObsidianOffLeavesWhatIsThere(t *testing.T) {
	t.Parallel()
	d := surfaceDeps(t)
	runDashboard(t, d, "")
	everyWriter(t, d)
	root, _ := d.vault()
	if err := os.Remove(filepath.Join(root, dashboard.SnippetFile)); err != nil {
		t.Fatal(err)
	}
	before := vaultFiles(t, d)

	d.Config.Dashboard.Surfaces = []config.Surface{config.Terminal}
	d.Config.TierMinimum = map[string]string{config.DefaultTier: "glm"} // changes a generated formula
	everyWriter(t, d)
	after := vaultFiles(t, d)
	for _, rel := range []string{dashboard.BaseFile, dashboard.PageFile, dashboard.SnippetFile, dashboard.ManifestFile} {
		if before[rel] != after[rel] {
			t.Errorf("%s changed:\n%s", rel, after[rel])
		}
	}
	if !strings.HasSuffix(after[fixtureDate+".md"], sections) {
		t.Errorf("the journal lost its sections:\n%s", after[fixtureDate+".md"])
	}
	for _, id := range []string{"web-14", "ritual-gcloud"} {
		if r := d.rec(t, id); r.Run != runOf(id) {
			t.Errorf("%s: run %q", id, r.Run)
		}
	}
}

// A migration gives no record a run either.
func TestObsidianOffMigrate(t *testing.T) {
	t.Parallel()
	d := migrateDeps(t, map[string]string{fixtureDate + ".md": string(readFixture(t))}, true)
	d.Config.Dashboard.Surfaces = []config.Surface{config.Terminal}
	out, err := d.migrate(t.Context(), MigrateInput{})
	if err != nil || len(out.Created) == 0 {
		t.Fatalf("%+v, %v", out, err)
	}
	for _, c := range out.Created {
		if r := d.rec(t, c.ID); r.Run != "" {
			t.Errorf("%s: run %q", c.ID, r.Run)
		}
	}
}

// The journal's other ways in embed no view: a note prepared ahead, and one a write opens.
func TestObsidianOffJournal(t *testing.T) {
	t.Parallel()
	for name, files := range map[string]map[string]string{
		"prepared": {"2026-10-19.md": "# Worklog — 2026-10-19\n\n## Objectives\n\n" + objectivesHeader + "| Ship it | done | ⬜ |\n"},
		"lazy":     nil,
	} {
		d := newDeps(t, monday, files, true)
		d.Config.Dashboard.Surfaces = []config.Surface{}
		var err error
		if name == "prepared" {
			_, err = d.dayOpen(t.Context(), DayOpenInput{})
		} else {
			_, err = d.statusSet(t.Context(), StatusSetInput{Label: "now", Text: "working"})
		}
		src := d.note(t, "2026-10-19")
		if err != nil || strings.Contains(src, "![[") || strings.Contains(src, note.LandedSection) {
			t.Errorf("%s: %v\n%s", name, err, src)
		}
	}
}

// With the terminal off, the pulse keeps nothing for it, which is no failure; Obsidian's page has it all.
func TestTerminalOffPulse(t *testing.T) {
	t.Parallel()
	d := surfaceDeps(t, config.Obsidian)
	if out := runPulse(t, d, `{"cap":3}`); out.Result != PulseWritten || out.NotKept != "" {
		t.Errorf("%+v", out)
	}
	if _, err := os.Stat(filepath.Join(d.StateDir, pulseFile)); err == nil {
		t.Errorf("%s was written", pulseFile)
	}
	d.Config.Dashboard.Surfaces = []config.Surface{config.Terminal}
	if out := runPulse(t, d, `{"cap":3}`); out.Result != PulseOff || out.Committed || out.Verdict == "" {
		t.Errorf("obsidian off: %+v", out)
	}
}

// `attention` lists the same with every surface off.
func TestAttentionWithNoSurface(t *testing.T) {
	t.Parallel()
	d := newDeps(t, monday, map[string]string{"items/a.md": "---\nstate: TODO\nkind: decision\ntitle: Pick one\n---\n"}, true)
	d.Config.Dashboard.Surfaces = []config.Surface{}
	out, err := d.attention(t.Context(), AttentionInput{})
	if err != nil || len(out.Async) != 1 {
		t.Errorf("%+v, %v", out, err)
	}
}
