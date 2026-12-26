package dashboard

import (
	"bytes"
	"slices"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"

	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
)

// onlyInserts reports whether got is old with lines added and none changed or removed.
func onlyInserts(old, got []byte) bool {
	rest := bytes.SplitAfter(got, []byte("\n"))
	for _, l := range bytes.SplitAfter(old, []byte("\n")) {
		i := slices.IndexFunc(rest, func(g []byte) bool { return bytes.Equal(g, l) })
		if i < 0 {
			return len(l) == 0
		}
		rest = rest[i+1:]
	}
	return true
}

// A vault written before *Waiting on you* gains the section and the view, and no other line
// changes.
func TestAddWaitingToAnExistingVault(t *testing.T) {
	t.Parallel()
	read := func(name string) []byte {
		b, err := goldens.ReadFile("testdata/" + name)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	oldPage, oldBase := read("before-waiting.md"), read("before-waiting.base")

	page := AddToPage(oldPage)
	if !bytes.Equal(page, Page()) {
		t.Errorf("page:\n%s", page)
	}
	if !bytes.Equal(AddToPage(page), page) {
		t.Error("a second add changes the page")
	}

	base := AddToBase(oldBase, config.Defaults())
	if !onlyInserts(oldBase, base) {
		t.Errorf("an old line changed:\n%s", base)
	}
	if !bytes.Equal(AddToBase(base, config.Defaults()), base) {
		t.Error("a second add changes the base")
	}
	var got, want struct {
		Formulas map[string]string
		Views    []map[string]any
	}
	for src, v := range map[string]any{string(base): &got, string(Base(config.Defaults())): &want} {
		if err := yaml.Unmarshal([]byte(src), v); err != nil {
			t.Fatalf("%v:\n%s", err, src)
		}
	}
	for _, name := range []string{ageFormula, askFormula, waitingActionFormula, dayItemFormula, dayPRFormula, dayDroppedFormula, dayWhyFormula} {
		if got.Formulas[name] == "" || got.Formulas[name] != want.Formulas[name] {
			t.Errorf("formula %s = %q", name, got.Formulas[name])
		}
	}
	var added []any
	for _, v := range got.Views[len(Views)-1:] {
		added = append(added, v["name"])
	}
	if !slices.Equal(added, []any{ViewWaiting, ViewLanded, ViewOpened, ViewMoving}) {
		t.Errorf("added views: %v", added)
	}
}

// Obsidian rewrites a base with its own indent, and the developer adds to it.
func TestAddToBaseKeepsTheDevelopersLayout(t *testing.T) {
	t.Parallel()
	old := []byte("views:\n- type: table\n  name: Mine\nformulas:\n    age: 'mine'\n# the end")
	got := AddToBase(old, config.Defaults())
	var b struct {
		Formulas map[string]string
		Views    []struct{ Name string }
	}
	if err := yaml.Unmarshal(got, &b); err != nil {
		t.Fatalf("%v:\n%s", err, got)
	}
	if b.Formulas[ageFormula] != "mine" || b.Formulas[askFormula] == "" || len(b.Views) != 5 || b.Views[1].Name != ViewWaiting {
		t.Errorf("got:\n%s", got)
	}
	if !strings.Contains(string(got), "# the end") {
		t.Errorf("lost a comment:\n%s", got)
	}
}

// A base that has *Waiting on you* from an earlier version gains the day's views alone.
func TestAddTheDaysViews(t *testing.T) {
	t.Parallel()
	src := "views:\n  - type: table\n    name: " + ViewWaiting + "\n  - type: table\n    name: " + ViewOpened + "\n    limit: 3\n"
	got := AddToBase([]byte(src), config.Defaults())
	var b struct {
		Formulas map[string]string
		Views    []struct {
			Name  string
			Limit int
		}
	}
	if err := yaml.Unmarshal(got, &b); err != nil {
		t.Fatalf("%v:\n%s", err, got)
	}
	if len(b.Views) != 4 || b.Views[1].Limit != 3 || b.Views[2].Name != ViewLanded || b.Views[3].Name != ViewMoving {
		t.Errorf("views: %+v", b.Views)
	}
	if b.Formulas[iconFormula] == "" || b.Formulas[dayWhyFormula] == "" || b.Formulas[askFormula] != "" {
		t.Errorf("formulas: %v", b.Formulas)
	}
}

// Each view of a day reads its own date key, against the embedding note's, and no event.
func TestDayViewsFilterOnTheNotesDate(t *testing.T) {
	t.Parallel()
	keys := map[string]string{ViewLanded: "closed", ViewOpened: "created", ViewMoving: "changed"}
	for _, v := range dayViews() {
		for _, want := range []string{"this.date.isEmpty() == false", keys[v.Name] + " == this.date", `kind != "event"`} {
			if !slices.Contains(v.Filters.And, want) {
				t.Errorf("%s lacks %s: %v", v.Name, want, v.Filters.And)
			}
		}
		if !slices.Contains(v.Order, formulaDayPR) || !slices.Contains(v.Order, formulaDayItem) {
			t.Errorf("%s columns: %v", v.Name, v.Order)
		}
	}
}

func TestAddLeavesWhatItCannotPlace(t *testing.T) {
	t.Parallel()
	for _, src := range []string{"mine\n", "", "views: []\n", "- a\n", ":\n:", "filters:\n  and: []\n"} {
		if got := AddToBase([]byte(src), config.Defaults()); string(got) != src {
			t.Errorf("base %q became %q", src, got)
		}
		if got := AddToPage([]byte(src)); string(got) != src {
			t.Errorf("page %q became %q", src, got)
		}
	}
	// A developer's page without the pulse keeps its order, the section before *Next*.
	got := string(AddToPage([]byte("# Mine\n\n## Next\n\nx\n")))
	want := "# Mine\n\n## Waiting on you\n\n![[Work items.base#Waiting on you]]\n\n## Next\n\nx\n"
	if got != want {
		t.Errorf("page = %q", got)
	}
}
