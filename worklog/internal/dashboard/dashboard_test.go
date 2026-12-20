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
func TestSnippetGolden(t *testing.T) {
	t.Parallel()
	golden(t, "quartermaster-dashboard.css", Snippet())
}

// schema is every name a view's filter may use: the record's frontmatter keys, and the file
// property Bases gives every note. Keep it in step with the record package's keys.
var schema = []string{
	record.KeyState, record.KeyKind, record.KeyTitle, record.KeyRepo, record.KeyRef, record.KeyBatch, record.KeyTier, record.KeyRoute,
	record.KeyLabels, record.KeySummary, record.KeyPR, record.KeyNext, record.KeyRun, record.KeyPane,
	record.KeyWS, record.KeyModel, record.KeyHarness, record.KeyCreated, record.KeyClosed, record.KeyDone,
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
		`- (kind == "issue" || kind == "batch")` + "\n        - state == \"TODO\"\n        - route.isEmpty() == false",
	} {
		if !strings.Contains(base, want) {
			t.Errorf("no %s in:\n%s", want, base)
		}
	}
}

func TestEveryFilterNamesOnlySchemaProperties(t *testing.T) {
	t.Parallel()
	var b struct {
		Filters  struct{ And []string }
		Formulas map[string]string
		Views    []struct {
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
			if !slices.Contains(schema, name) && name != "file" && name != "formula" && name != "link" && name != "if" && name != "properties" {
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
			if !strings.HasPrefix(c, formulaPrefix) {
				check(v.Name+" order", c)
			} else if _, ok := b.Formulas[strings.TrimPrefix(c, formulaPrefix)]; !ok {
				t.Errorf("%s: column %s is no formula of the base", v.Name, c)
			}
		}
		for _, s := range v.Sort {
			check(v.Name+" sort", s.Property)
		}
		if v.Name != Views[0] && len(v.Sort) != 0 {
			t.Errorf("%s is sorted: only Next is", v.Name)
		}
		if v.GroupBy.Property != "" {
			check(v.Name+" groupBy", v.GroupBy.Property)
		}
	}
}

func TestNextIsDerivedAndSortedByRankThenNext(t *testing.T) {
	t.Parallel()
	var b struct {
		Views []struct {
			Name    string
			Limit   int
			Filters struct{ And []string }
			Sort    []struct{ Property, Direction string }
		}
	}
	if err := yaml.Unmarshal(Base(), &b); err != nil {
		t.Fatal(err)
	}
	v := b.Views[0]
	want := []string{formulaRank, record.KeyNext}
	if v.Name != ViewNext || len(v.Sort) != 2 || v.Sort[0].Property != want[0] || v.Sort[1].Property != want[1] ||
		v.Sort[0].Direction != "ASC" || v.Sort[1].Direction != "ASC" {
		t.Errorf("Next's sort is %+v", v.Sort)
	}
	if v.Limit != nextLimit {
		t.Errorf("Next's limit is %d, want %d", v.Limit, nextLimit)
	}
	if !slices.Contains(v.Filters.And, formulaRank+" > 0") {
		t.Errorf("Next does not filter on the rank: %v", v.Filters.And)
	}
	for _, e := range v.Filters.And {
		if strings.Contains(e, record.KeyNext+".isEmpty() == false") && !strings.HasPrefix(e, formulaRank) {
			t.Errorf("Next still requires a next rank: %s", e)
		}
	}
}

// The rank formula lists its cases in the order of the ranks, so the first that matches is the
// one Rank returns: IN_REVIEW before a question, before a decision, before a pin.
func TestRankFormulaFollowsRank(t *testing.T) {
	t.Parallel()
	f := rank()
	var last int
	for _, part := range []string{
		`state == "DONE"`, `state == "IN_REVIEW", 1`, `summary.startsWith("question:")`, `kind == "decision" || kind == "triage", 3`,
		`next.isEmpty() == false, 4`,
	} {
		i := strings.Index(f, part)
		if i < 0 || i < last {
			t.Fatalf("%q is missing or out of order in %s", part, f)
		}
		last = i
	}
}

func TestRank(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		r    record.Record
		want int
	}{
		"in review, no next":        {record.Record{State: note.InReview}, RankReview},
		"in review, pinned":         {record.Record{State: note.InReview, Next: 1, Summary: "question: x"}, RankReview},
		"question":                  {record.Record{State: note.Waiting, Summary: "question: which?"}, RankAsked},
		"stuck":                     {record.Record{State: note.Waiting, Summary: "stuck: CI"}, RankAsked},
		"stalled":                   {record.Record{State: note.Waiting, Summary: "stalled: x"}, RankAsked},
		"decision":                  {record.Record{State: note.Waiting, Kind: record.KindDecision}, RankDecision},
		"triage":                    {record.Record{State: note.Todo, Kind: record.KindTriage}, RankDecision},
		"pinned":                    {record.Record{State: note.Todo, Next: 3}, RankPinned},
		"plain":                     {record.Record{State: note.Todo, Kind: record.KindIssue, Summary: "queued"}, NotRanked},
		"action kind is not ranked": {record.Record{State: note.Waiting, Kind: record.KindAction}, NotRanked},
		"done and pinned":           {record.Record{State: note.Done, Next: 1}, NotRanked},
		"dropped in review":         {record.Record{State: note.Dropped, Summary: "stuck:"}, NotRanked},
	} {
		if got := Rank(tc.r); got != tc.want {
			t.Errorf("%s: rank %d, want %d", name, got, tc.want)
		}
	}
}

// An IN_REVIEW record with no `next` sorts before every other ranked record: it ranks first.
func TestInReviewWithNoNextComesFirst(t *testing.T) {
	t.Parallel()
	review := Rank(record.Record{State: note.InReview})
	for _, r := range []record.Record{
		{State: note.Waiting, Summary: "question: x"}, {State: note.Waiting, Kind: record.KindDecision}, {State: note.Todo, Next: 1},
	} {
		if got := Rank(r); got <= review {
			t.Errorf("%+v ranks %d, not after IN_REVIEW's %d", r, got, review)
		}
	}
	if review != 1 {
		t.Errorf("IN_REVIEW ranks %d, want 1", review)
	}
}

func TestDeep(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		tier, summary string
		want          bool
	}{
		"design":       {"design", "", true},
		"architecture": {"architecture", "question: x", true},
		"stuck":        {"", "stuck: CI is red", true},
		"stuck, tier":  {"quick-fix", "stuck: x", true},
		"question":     {"", "question: x", false},
		"no tier":      {"", "", false},
		"other tier":   {"complex-implementation", "stalled: x", false},
	} {
		if got := Deep(tc.tier, tc.summary); got != tc.want {
			t.Errorf("%s: %v, want %v", name, got, tc.want)
		}
	}
}

// The two views are one filter and its negation: a record that waits is in exactly one.
func TestQuickAndDesignSplitTheWaitingFilter(t *testing.T) {
	t.Parallel()
	var b struct {
		Views []struct {
			Name    string
			Filters struct{ And []string }
		}
	}
	if err := yaml.Unmarshal(Base(), &b); err != nil {
		t.Fatal(err)
	}
	by := map[string][]string{}
	for _, v := range b.Views {
		by[v.Name] = v.Filters.And
	}
	quick, design := by[ViewQuick], by[ViewDesign]
	n := len(waiting())
	if len(quick) != n+1 || len(design) != n+1 || !slices.Equal(quick[:n], design[:n]) || !slices.Equal(quick[:n], waiting()) {
		t.Fatalf("the views do not share the waiting filter:\nquick %v\ndesign %v", quick, design)
	}
	if quick[n] != "!"+design[n] {
		t.Errorf("quick is %q, want the negation of design's %q", quick[n], design[n])
	}
	for _, want := range []string{`tier == "design"`, `tier == "architecture"`, `summary.startsWith("stuck:")`} {
		if !strings.Contains(design[n], want) {
			t.Errorf("deep lacks %s: %s", want, design[n])
		}
	}
}

func TestActionFormula(t *testing.T) {
	t.Parallel()
	f := action()
	for _, want := range []string{
		`run.isEmpty()`, `state == "DONE"`, `state == "DROPPED"`, `link(run, `,
		`if(state == "IN_REVIEW", "🔍 review"`, `"▶ " + route`, `"💬 discuss"`,
	} {
		if !strings.Contains(f, want) {
			t.Errorf("action formula lacks %s: %s", want, f)
		}
	}
}

func TestEveryViewShowsTheRepoAndTheAction(t *testing.T) {
	t.Parallel()
	var b struct {
		Views []struct {
			Name  string
			Order []string
		}
	}
	if err := yaml.Unmarshal(Base(), &b); err != nil {
		t.Fatal(err)
	}
	for _, v := range b.Views {
		for _, col := range []string{record.KeyRepo, formulaAction} {
			if !slices.Contains(v.Order, col) {
				t.Errorf("%s lacks %s: %v", v.Name, col, v.Order)
			}
		}
		if slices.Contains(v.Order, record.KeyRun) {
			t.Errorf("%s shows the raw run URL", v.Name)
		}
	}
}

func TestPageIsScopedAndLeavesThePulseSpot(t *testing.T) {
	t.Parallel()
	page := string(Page())
	if !strings.HasPrefix(page, "---\ncssclasses:\n  - "+PageClass+"\n---\n") {
		t.Errorf("no cssclasses front matter:\n%s", page)
	}
	if !strings.Contains(page, PulseStart+PulseEnd) {
		t.Errorf("no empty pulse block:\n%s", page)
	}
	if strings.Index(page, PulseStart) > strings.Index(page, "## "+Views[0]) {
		t.Errorf("the pulse is not above the views:\n%s", page)
	}
}

func TestPageKeepsThePulse(t *testing.T) {
	t.Parallel()
	cur := bytes.Replace(Page(), []byte(PulseStart+PulseEnd), []byte(PulseStart+"\n> [!tip] AFK ok\n"+PulseEnd), 1)
	if got := PageKeeping(cur); !bytes.Equal(got, cur) {
		t.Errorf("the pulse was lost:\n%s", got)
	}
	if got := PageKeeping([]byte("# my layout\n")); !bytes.Equal(got, Page()) {
		t.Errorf("a page with no markers did not get an empty block:\n%s", got)
	}
}

// Every rule of the snippet is under the page's class: no other note changes.
func TestSnippetIsScopedToThePage(t *testing.T) {
	t.Parallel()
	for _, line := range strings.Split(string(Snippet()), "\n") {
		if strings.HasSuffix(line, "{") || strings.HasSuffix(line, ",") {
			if !strings.HasPrefix(line, "."+PageClass+" ") {
				t.Errorf("unscoped selector: %q", line)
			}
		}
	}
	if strings.Contains(string(Snippet()), "{{") {
		t.Error("an unreplaced placeholder")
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
