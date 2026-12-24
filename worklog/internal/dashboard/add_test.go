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
	for _, name := range []string{ageFormula, askFormula, waitingActionFormula} {
		if got.Formulas[name] == "" || got.Formulas[name] != want.Formulas[name] {
			t.Errorf("formula %s = %q", name, got.Formulas[name])
		}
	}
	last := got.Views[len(got.Views)-1]
	if len(got.Views) != len(Views) || last["name"] != ViewWaiting {
		t.Errorf("views: %v", got.Views)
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
	if b.Formulas[ageFormula] != "mine" || b.Formulas[askFormula] == "" || len(b.Views) != 2 || b.Views[1].Name != ViewWaiting {
		t.Errorf("got:\n%s", got)
	}
	if !strings.Contains(string(got), "# the end") {
		t.Errorf("lost a comment:\n%s", got)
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
