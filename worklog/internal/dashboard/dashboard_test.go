package dashboard

import (
	"bytes"
	"embed"
	"flag"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"

	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
)

var update = flag.Bool("update", false, "rewrite the golden files")

// Embedded, not read from disk: a file the test opens by a relative path keys Go's test cache
// by its path in the checkout, so every fresh jj workspace would re-run this package.
//
//go:embed testdata
var goldens embed.FS

func golden(t *testing.T, name string, got []byte) {
	t.Helper()
	if *update {
		// The embedded copy is the one from before the write: there is nothing to compare.
		if err := os.WriteFile(filepath.Join("testdata", name), got, 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := goldens.ReadFile("testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Errorf("%s differs from its golden file (run with -update):\n%s", name, got)
	}
}

func TestBaseGolden(t *testing.T) { t.Parallel(); golden(t, BaseFile, Base()) }
func TestPageGolden(t *testing.T) { t.Parallel(); golden(t, PageFile, Page()) }

// schema is every name a view's filter may use: the record's frontmatter keys, and the file
// property Bases gives every note. Keep it in step with the record package's keys.
var schema = []string{
	record.KeyState, record.KeyKind, record.KeyTitle, record.KeyRepo, record.KeyRef, record.KeyTier, record.KeyRoute,
	record.KeyLabels, record.KeySummary, record.KeyPR, record.KeyNext, record.KeyRun, record.KeyPane,
	record.KeyWS, record.KeyCreated, record.KeyClosed, record.KeyDone,
}

// The views tell kinds apart by the `kind` property: no view reads a file name (ADR 0021).
func TestViewsFilterOnKindNotFileNames(t *testing.T) {
	t.Parallel()
	base := string(Base())
	if strings.Contains(base, "file.name") {
		t.Errorf("a view reads the file name:\n%s", base)
	}
	for _, want := range []string{
		`kind == "decision"`, `kind == "triage"`, `kind == "action"`, `kind == "ritual"`, `kind == "event"`,
		`- kind == "issue"` + "\n        - state == \"TODO\"\n        - route.isEmpty() == false",
	} {
		if !strings.Contains(base, want) {
			t.Errorf("no %s in:\n%s", want, base)
		}
	}
}

func TestEveryFilterNamesOnlySchemaProperties(t *testing.T) {
	t.Parallel()
	var b struct {
		Filters struct{ And []string }
		Views   []struct {
			Name    string
			Filters struct{ And []string }
			Order   []string
			Sort    []struct{ Property string }
			GroupBy struct{ Property string }
		}
	}
	if err := yaml.Unmarshal(Base(), &b); err != nil {
		t.Fatal(err)
	}
	if len(b.Views) != len(Views) {
		t.Fatalf("%d views, want %d", len(b.Views), len(Views))
	}
	check := func(where, expr string) {
		t.Helper()
		for _, name := range properties(expr) {
			if !slices.Contains(schema, name) && name != "file" {
				t.Errorf("%s: %q names %q, which is not a record property", where, expr, name)
			}
		}
	}
	for _, e := range b.Filters.And {
		check("base", e)
	}
	for i, v := range b.Views {
		if v.Name != Views[i] {
			t.Errorf("view %d is %q, want %q", i, v.Name, Views[i])
		}
		for _, e := range v.Filters.And {
			check(v.Name, e)
		}
		for _, c := range v.Order {
			if c != formulaIcon {
				check(v.Name+" order", c)
			}
		}
		for _, s := range v.Sort {
			check(v.Name+" sort", s.Property)
		}
		if v.GroupBy.Property != "" {
			check(v.Name+" groupBy", v.GroupBy.Property)
		}
	}
}

func TestNextIsSortedByNextAscending(t *testing.T) {
	t.Parallel()
	var b struct {
		Views []struct {
			Name string
			Sort []struct{ Property, Direction string }
		}
	}
	if err := yaml.Unmarshal(Base(), &b); err != nil {
		t.Fatal(err)
	}
	s := b.Views[0].Sort
	if b.Views[0].Name != ViewNext || len(s) != 1 || s[0].Property != record.KeyNext || s[0].Direction != "ASC" {
		t.Errorf("Next's sort is %+v", s)
	}
}

func TestIconFormulaCoversEveryState(t *testing.T) {
	t.Parallel()
	f := icon()
	for _, s := range []note.State{note.Todo, note.InProgress, note.InReview, note.Waiting, note.Done, note.Dropped} {
		if !bytes.Contains([]byte(f), []byte(string(s.Icon()))) {
			t.Errorf("icon formula lacks %s's icon: %s", s, f)
		}
	}
}

func TestPropertiesTokenizer(t *testing.T) {
	t.Parallel()
	for expr, want := range map[string][]string{
		`state != "DONE"`:                         {"state"},
		`next.isEmpty() == false`:                 {"next"},
		`file.inFolder("items")`:                  {"file"},
		`file.name.startsWith("x y") && pr == 1`:  {"file", "pr"},
		`(a == "b c" || d.startsWith("e")) && !f`: {"a", "d", "f"},
	} {
		if got := properties(expr); !slices.Equal(got, want) {
			t.Errorf("%s: got %v, want %v", expr, got, want)
		}
	}
}

// properties returns the property each identifier chain of a filter expression starts at:
// string literals skipped, a chain `a.b(...)` named by its head `a`, the literals true, false
// and null ignored. It is a scanner, not a parser of the expression's grammar.
func properties(expr string) []string {
	var out []string
	for i := 0; i < len(expr); {
		c := expr[i]
		switch {
		case c == '"' || c == '\'':
			i++
			for i < len(expr) && expr[i] != c {
				if expr[i] == '\\' {
					i++
				}
				i++
			}
			i++
		case c == '_' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z':
			j := i
			for j < len(expr) && (expr[j] == '_' || expr[j] == '.' || expr[j] >= 'a' && expr[j] <= 'z' ||
				expr[j] >= 'A' && expr[j] <= 'Z' || expr[j] >= '0' && expr[j] <= '9') {
				j++
			}
			head, _, _ := cutDot(expr[i:j])
			if head != "true" && head != "false" && head != "null" {
				out = append(out, head)
			}
			i = j
		default:
			i++
		}
	}
	return out
}

func cutDot(s string) (head, rest string, ok bool) {
	for i := range len(s) {
		if s[i] == '.' {
			return s[:i], s[i+1:], true
		}
	}
	return s, "", false
}
