package dashboard

import (
	"bytes"
	"slices"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"

	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/viewmodel"
)

func fixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := goldens.ReadFile("testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func keep(t *testing.T, cur Files, mode Mode) (Files, []string) {
	t.Helper()
	next, warnings, err := Upkeep(cur, config.Defaults(), mode)
	if err != nil {
		t.Fatal(err)
	}
	return next, warnings
}

// edit is src with old, which it must hold, replaced once.
func edit(t *testing.T, src []byte, old, by string) []byte {
	t.Helper()
	if !bytes.Contains(src, []byte(old)) {
		t.Fatalf("no %q in:\n%s", old, src)
	}
	return []byte(strings.Replace(string(src), old, by, 1))
}

type decoded struct {
	Formulas map[string]string
	Views    []struct {
		Name  string
		Limit int
		Order []string
	}
}

func decode(t *testing.T, src []byte) (b decoded) {
	t.Helper()
	if err := yaml.Unmarshal(src, &b); err != nil {
		t.Fatalf("%v:\n%s", err, src)
	}
	return b
}

func (b decoded) view(name string) int {
	for i, v := range b.Views {
		if v.Name == name {
			return i
		}
	}
	return -1
}

// What older worklogs wrote, with no manifest and unedited, becomes what this one generates, in
// Obsidian's layout or ours; a second upkeep changes nothing.
func TestUpkeepRegeneratesOldFiles(t *testing.T) {
	t.Parallel()
	var v any
	if err := yaml.Unmarshal(fixture(t, "before-choices.base"), &v); err != nil {
		t.Fatal(err)
	}
	relaid, err := yaml.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	for name, cur := range map[string]Files{
		"before waiting":  {Base: fixture(t, "before-waiting.base"), Page: fixture(t, "before-waiting.md")},
		"before choices":  {Base: fixture(t, "before-choices.base"), Page: Page(), Snippet: Snippet()},
		"before manifest": {Base: fixture(t, "before-manifest.base"), Page: Page(), Snippet: Snippet()},
		"laid out anew":   {Base: relaid, Page: Page()},
	} {
		next, warnings := keep(t, cur, Refresh)
		if !bytes.Equal(next.Base, Base(config.Defaults())) || !bytes.Equal(next.Page, Page()) || len(warnings) != 0 {
			t.Errorf("%s: warnings %q, base:\n%s\npage:\n%s", name, warnings, next.Base, next.Page)
		}
		if (next.Snippet == nil) != (cur.Snippet == nil) {
			t.Errorf("%s: a refresh made a file", name)
		}
		again, warnings := keep(t, next, Refresh)
		if !bytes.Equal(again.Base, next.Base) || !bytes.Equal(again.Manifest, next.Manifest) || len(warnings) != 0 {
			t.Errorf("%s: a second upkeep changed something: %q", name, warnings)
		}
	}
}

// The first dashboard, older than *Quick feedback* and *Design session*, gains them, unedited or
// not; a page of the developer's does not embed them.
func TestUpkeepRegeneratesTheFirstDashboard(t *testing.T) {
	t.Parallel()
	src, page := fixture(t, "first.base"), fixture(t, "first.md")
	next, warnings := keep(t, Files{Base: src, Page: page}, Refresh)
	if !bytes.Equal(next.Base, Base(config.Defaults())) || !bytes.Equal(next.Page, Page()) || len(warnings) != 0 {
		t.Errorf("warnings %q, base:\n%s\npage:\n%s", warnings, next.Base, next.Page)
	}
	again, warnings := keep(t, next, Refresh)
	if !bytes.Equal(again.Base, next.Base) || !bytes.Equal(again.Manifest, next.Manifest) || len(warnings) != 0 {
		t.Errorf("a second upkeep changed something: %q", warnings)
	}

	mine := Files{Base: edit(t, src, "summary, next]", "next]"), Page: append(page, "\nmine\n"...)}
	next, warnings = keep(t, mine, Refresh)
	if !hasView(next.Base, viewmodel.SectionQuick) || !hasView(next.Base, viewmodel.SectionDesign) || embeds(next.Page)(viewmodel.SectionQuick) ||
		len(warnings) != 2 || !strings.Contains(warnings[0], `view "Next"`) || !strings.Contains(warnings[1], partPage) {
		t.Errorf("edited: warnings %q, base:\n%s\npage:\n%s", warnings, next.Base, next.Page)
	}
	if b := decode(t, next.Base); slices.Contains(b.Views[b.view(viewmodel.SectionNext)].Order, "summary") {
		t.Errorf("the edit was lost:\n%s", next.Base)
	}
}

// An edited view stays, the untouched parts beside it are brought up to date, and the warning
// names the view until the developer runs the command.
func TestUpkeepKeepsAnEditedPart(t *testing.T) {
	t.Parallel()
	old := edit(t, fixture(t, "before-choices.base"), "    limit: 20\n", "    limit: 7\n")
	old = append(old, "  - type: table\n    name: Mine\n    order: [title]\nproperties:\n  title:\n    displayName: Work\n"...)
	// The edit is to a view whose generated content changed since.
	old = edit(t, old, "formula.ask: 520", "formula.ask: 700")
	cur := Files{Base: old, Page: Page()}

	next, warnings := keep(t, cur, Refresh)
	b, want := decode(t, next.Base), decode(t, Base(config.Defaults()))
	if b.Formulas[sendBackFormula] == "" || b.Formulas[askFormula] != want.Formulas[askFormula] {
		t.Errorf("formulas: %v", b.Formulas)
	}
	if b.Views[b.view(viewmodel.SectionNext)].Limit != 7 || b.view("Mine") < 0 || slices.Contains(b.Views[b.view(viewmodel.SectionWaiting)].Order, formulaSendBack) ||
		!bytes.Contains(next.Base, []byte("displayName: Work")) {
		t.Errorf("an edit was lost:\n%s", next.Base)
	}
	if len(warnings) != 1 || !strings.HasPrefix(warnings[0], BaseFile+" keeps the developer's ") || !strings.Contains(warnings[0], `view "Waiting on you"`) {
		t.Errorf("warnings %q", warnings)
	}
	if _, again := keep(t, next, Refresh); !slices.Equal(again, warnings) {
		t.Errorf("a second refresh warns %q, want %q", again, warnings)
	}
	settled, warnings := keep(t, next, Write)
	if !bytes.Equal(settled.Base, next.Base) || len(warnings) != 1 {
		t.Errorf("the command: %q\n%s", warnings, settled.Base)
	}
	if _, warnings = keep(t, settled, Refresh); len(warnings) != 0 {
		t.Errorf("warns of a settled edit: %q", warnings)
	}
	if forced, _ := keep(t, settled, Force); !bytes.Equal(forced.Base, Base(config.Defaults())) {
		t.Errorf("forced:\n%s", forced.Base)
	}
}

// A part the developer takes out is not put back, and a view the page shows, or a formula, is
// missed by name.
func TestUpkeepNamesWhatIsMissing(t *testing.T) {
	t.Parallel()
	cur, _ := keep(t, Files{}, Write)
	_, root := baseRoot(cur.Base)
	views := lookup(root, "views")
	views.Content = slices.DeleteFunc(views.Content, func(v *yaml.Node) bool { return viewName(v) == viewmodel.SectionBacklog })
	formulas := lookup(root, "formulas")
	i := slices.IndexFunc(formulas.Content, func(n *yaml.Node) bool { return n.Value == ageFormula })
	formulas.Content = slices.Delete(formulas.Content, i, i+2)
	src, err := yaml.Marshal(root)
	if err != nil {
		t.Fatal(err)
	}
	cur.Base = src
	next, warnings := keep(t, cur, Refresh)
	if !bytes.Equal(next.Base, src) || len(warnings) != 1 || !strings.Contains(warnings[0], `lacks formula "age", view "Backlog"`) {
		t.Errorf("warnings %q, base:\n%s", warnings, next.Base)
	}
	cur.Page = edit(t, cur.Page, "\n## Backlog\n\n"+embedOf(viewmodel.SectionBacklog)+"\n", "")
	if _, warnings = keep(t, cur, Refresh); slices.ContainsFunc(warnings, func(w string) bool { return strings.Contains(w, viewmodel.SectionBacklog) }) {
		t.Errorf("misses a view nothing shows: %q", warnings)
	}
}

// The page embeds no view of a day, but each day's note does: one taken out is missed.
func TestUpkeepMissesADaysView(t *testing.T) {
	t.Parallel()
	cur, _ := keep(t, Files{}, Write)
	_, root := baseRoot(cur.Base)
	views := lookup(root, "views")
	views.Content = slices.DeleteFunc(views.Content, func(v *yaml.Node) bool { return viewName(v) == viewmodel.SectionLanded })
	src, err := yaml.Marshal(root)
	if err != nil {
		t.Fatal(err)
	}
	cur.Base = src
	next, warnings := keep(t, cur, Refresh)
	if !bytes.Equal(next.Base, src) || len(warnings) != 1 || !strings.Contains(warnings[0], `lacks view "Landed"`) {
		t.Errorf("warnings %q, base:\n%s", warnings, next.Base)
	}
}

// A server still running an older binary leaves what a newer one generated.
func TestUpkeepLeavesALaterGeneration(t *testing.T) {
	t.Parallel()
	cur, _ := keep(t, Files{}, Write)
	later := edit(t, cur.Base, "⤴ jump", "⤴ go")
	_, root := baseRoot(later)
	now := nodeDigest(lookup(lookup(root, "formulas"), actionFormula))
	gen := nodeDigest(lookup(lookup(mustMapping(cur.Base), "formulas"), actionFormula))
	cur.Base = later
	cur.Manifest = edit(t, cur.Manifest, `"formula \"action\"": [`, `"formula \"action\"": ["`+gen+`", "`+now+`"], "was": [`)
	next, warnings := keep(t, cur, Refresh)
	if !bytes.Equal(next.Base, later) || len(warnings) != 1 || !strings.Contains(warnings[0], `formula "action" of a later generation`) {
		t.Errorf("warnings %q", warnings)
	}
	// This binary may be the current one, gone back to an earlier text: the warning says what ends it.
	if len(warnings) == 1 && !strings.Contains(warnings[0], "went back to an earlier text") {
		t.Errorf("the warning names old binaries alone: %q", warnings)
	}
	if next, _ = keep(t, cur, Write); bytes.Equal(next.Base, later) {
		t.Error("the command did not write its own generation")
	}
	if _, warnings = keep(t, next, Refresh); len(warnings) != 0 {
		t.Errorf("warns after the command wrote its own: %q", warnings)
	}
}

// A file that is no base, a page laid out by hand and a manifest that does not decode are left.
func TestUpkeepLeavesWhatItCannotRead(t *testing.T) {
	t.Parallel()
	for _, src := range []string{"mine\n", "", "- a\n", ":\n:", "views: 3\n"} {
		cur := Files{Base: []byte(src), Page: []byte("# mine\n")}
		next, warnings := keep(t, cur, Write)
		if string(next.Base) != src || string(next.Page) != "# mine\n" || len(warnings) == 0 {
			t.Errorf("%q: warnings %q, base %q, page %q", src, warnings, next.Base, next.Page)
		}
		if _, warnings = keep(t, next, Refresh); len(warnings) != 0 {
			t.Errorf("%q: warns of a settled file: %q", src, warnings)
		}
		if next, _ = keep(t, cur, Force); !bytes.Equal(next.Base, Base(config.Defaults())) {
			t.Errorf("%q forced: %q", src, next.Base)
		}
	}
	if _, _, err := Upkeep(Files{Manifest: []byte("{")}, config.Defaults(), Refresh); err == nil {
		t.Error("a broken manifest is read")
	}
}

// The page's section comes with the view, once: taken out, it stays out.
func TestUpkeepAddsTheWaitingSectionOnce(t *testing.T) {
	t.Parallel()
	mine := append(fixture(t, "before-waiting.md"), "\nmine\n"...)
	next, _ := keep(t, Files{Base: fixture(t, "before-waiting.base"), Page: mine}, Refresh)
	if !bytes.Contains(next.Page, []byte(embedOf(viewmodel.SectionWaiting))) || !bytes.HasSuffix(next.Page, []byte("\nmine\n")) {
		t.Fatalf("page:\n%s", next.Page)
	}
	next.Page = mine
	if again, _ := keep(t, next, Refresh); !bytes.Equal(again.Page, mine) {
		t.Errorf("the section came back:\n%s", again.Page)
	}
	// With no base there is no view to embed.
	if next, _ = keep(t, Files{Page: mine}, Refresh); !bytes.Equal(next.Page, mine) || next.Base != nil {
		t.Errorf("page:\n%s", next.Page)
	}
}

// Without a manifest, a view the developer took out stays out, on every upkeep, and a page made
// anew does not embed it.
func TestUpkeepNeverPutsBackAViewTakenOut(t *testing.T) {
	t.Parallel()
	_, root := baseRoot(fixture(t, "before-choices.base"))
	views := lookup(root, "views")
	views.Content = slices.DeleteFunc(views.Content, func(v *yaml.Node) bool { return viewName(v) == viewmodel.SectionBacklog })
	src, err := yaml.Marshal(root)
	if err != nil {
		t.Fatal(err)
	}
	cur := Files{Base: src, Page: Page()}
	for i, mode := range []Mode{Refresh, Refresh, Write, Refresh} {
		next, warnings := keep(t, cur, mode)
		if hasView(next.Base, viewmodel.SectionBacklog) || len(warnings) != 1 || !strings.Contains(warnings[0], `lacks view "Backlog"`) {
			t.Fatalf("upkeep %d: warnings %q, base:\n%s", i, warnings, next.Base)
		}
		cur = next
	}
	cur.Page = nil
	next, _ := keep(t, cur, Write)
	if embeds(next.Page)(viewmodel.SectionBacklog) || !embeds(next.Page)(viewmodel.SectionQueue) {
		t.Errorf("page:\n%s", next.Page)
	}
	if _, warnings := keep(t, next, Refresh); len(warnings) != 0 {
		t.Errorf("warnings %q", warnings)
	}
}

// The view filter's formula follows the config's profiles, back to an earlier list too.
func TestUpkeepFollowsTheProfiles(t *testing.T) {
	t.Parallel()
	with := func(project string) config.Config {
		return config.Config{Profile: map[string]config.Profile{"work": {Projects: []string{project}}}}
	}
	cur, _, err := Upkeep(Files{}, with("a/one"), Write)
	for _, project := range []string{"a/two", "a/one"} {
		var warnings []string
		if err == nil {
			cur, warnings, err = Upkeep(cur, with(project), Refresh)
		}
		if err != nil || len(warnings) != 0 || !strings.Contains(string(cur.Base), project) {
			t.Errorf("%s: %q, %v, base:\n%s", project, warnings, err, cur.Base)
		}
	}
}
