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

	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/dashboard/basestest"
	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
	"github.com/firefly-engineering/quartermaster/worklog/internal/viewmodel"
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

func TestBaseGolden(t *testing.T) { t.Parallel(); golden(t, BaseFile, Base(config.Defaults())) }
func TestPageGolden(t *testing.T) { t.Parallel(); golden(t, PageFile, Page()) }
func TestSnippetGolden(t *testing.T) {
	t.Parallel()
	golden(t, "quartermaster-dashboard.css", Snippet())
}

// schema is every name a view's filter may use: the record's frontmatter keys, and the file
// property Bases gives every note. Keep it in step with the record package's keys.
var schema = []string{
	record.KeyState, record.KeyKind, record.KeyTitle, record.KeyRepo, record.KeyRef, record.KeyBatch, record.KeyTier, record.KeyRoute,
	record.KeyLabels, record.KeySummary, record.KeyPR, record.KeyLinks, record.KeyNext, record.KeyRun, record.KeyPane,
	record.KeyWS, record.KeyModel, record.KeyHarness, record.KeyHarnessVersion, record.KeyReport, record.KeyPhase, record.KeyStage, record.KeyOldPublish,
	record.KeyBranch, record.KeyForced, record.KeyGate, record.KeyRefusal, record.KeyHeldReason, record.KeyHeldSince, record.KeyOverdue, record.KeyBlocked, record.KeySince, record.KeyCreated, record.KeyClosed, record.KeyChanged, record.KeyDone,
}

// The views tell kinds apart by the `kind` property: no view reads a file name (ADR 0021).
func TestViewsFilterOnKindNotFileNames(t *testing.T) {
	t.Parallel()
	base := string(Base(config.Defaults()))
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

// A record that waits by its kind often has no summary: *Still moving* then says the prompt its
// agent waits at, else the kind, never nothing.
func TestDayWhyWithoutSummary(t *testing.T) {
	t.Parallel()
	got := dayWhy()
	fallback := `summary.isEmpty() == false, summary, if(` + blocked() + `, "` + viewmodel.AskBlocked + `", if(` + waitsByKind() + `, kind, ""))))`
	if !strings.HasSuffix(got, fallback) {
		t.Errorf("day_why is\n%s\nwant it to end in\n%s", got, fallback)
	}
}

func TestEveryFilterNamesOnlySchemaProperties(t *testing.T) {
	t.Parallel()
	configs := map[string]config.Config{
		"defaults": config.Defaults(),
		"ranked": {
			Models: []config.Model{{Name: "haiku"}, {Name: "sonnet"}, {Name: "opus"}},
			TierMinimum: map[string]string{
				config.DefaultTier:     "sonnet",
				"basic-implementation": "haiku",
				"architecture":         "opus",
			},
		},
	}
	for cfgName, cfg := range configs {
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
		if err := yaml.Unmarshal(Base(cfg), &b); err != nil {
			t.Fatalf("%s: %v", cfgName, err)
		}
		want := slices.Concat(viewmodel.PageSections, note.DaySections)
		if len(b.Views) != len(want) {
			t.Fatalf("%s: %d views, want %d", cfgName, len(b.Views), len(want))
		}
		check := func(where, expr string) {
			t.Helper()
			for _, name := range properties(strings.ReplaceAll(expr, thisDate, "file")) {
				if !slices.Contains(schema, name) && name != "file" && name != "formula" && name != "link" && name != "if" && name != "properties" && name != "date" && name != "relative" && name != "mtime" &&
					!slices.Contains([]string{"map", "value", "join", "toString", "isEmpty"}, name) {
					t.Errorf("%s %s: %q names %q, which is not a record property", cfgName, where, expr, name)
				}
			}
		}
		for _, e := range b.Filters.And {
			check("base", e)
		}
		for name, expr := range b.Formulas {
			check("formula "+name, expr)
		}
		for i, v := range b.Views {
			if v.Name != want[i] {
				t.Errorf("%s: view %d is %q, want %q", cfgName, i, v.Name, want[i])
			}
			for _, e := range v.Filters.And {
				check(v.Name, e)
			}
			for _, c := range v.Order {
				if !strings.HasPrefix(c, formulaPrefix) {
					check(v.Name+" order", c)
				} else if _, ok := b.Formulas[strings.TrimPrefix(c, formulaPrefix)]; !ok {
					t.Errorf("%s %s: column %s is no formula of the base", cfgName, v.Name, c)
				}
			}
			for _, s := range v.Sort {
				check(v.Name+" sort", s.Property)
			}
			if v.Name != viewmodel.SectionNext && len(v.Sort) != 0 {
				t.Errorf("%s %s is sorted: only Next is", cfgName, v.Name)
			}
			if v.GroupBy.Property != "" {
				check(v.Name+" groupBy", v.GroupBy.Property)
			}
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
	if err := yaml.Unmarshal(Base(config.Defaults()), &b); err != nil {
		t.Fatal(err)
	}
	v := b.Views[slices.Index(viewmodel.PageSections, viewmodel.SectionNext)]
	want := []string{formulaRank, record.KeyNext}
	if v.Name != viewmodel.SectionNext || len(v.Sort) != 2 || v.Sort[0].Property != want[0] || v.Sort[1].Property != want[1] ||
		v.Sort[0].Direction != "ASC" || v.Sort[1].Direction != "ASC" {
		t.Errorf("Next's sort is %+v", v.Sort)
	}
	if v.Limit != viewmodel.NextLimit {
		t.Errorf("Next's limit is %d, want %d", v.Limit, viewmodel.NextLimit)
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
		`state == "DONE"`, `state == "IN_REVIEW", 1`, `phase == "question"`, `summary.startsWith("question:")`, `kind == "decision" || kind == "triage", 3`,
		`next.isEmpty() == false, 4`,
	} {
		i := strings.Index(f, part)
		if i < 0 || i < last {
			t.Fatalf("%q is missing or out of order in %s", part, f)
		}
		last = i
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
	if err := yaml.Unmarshal(Base(config.Defaults()), &b); err != nil {
		t.Fatal(err)
	}
	by := map[string][]string{}
	for _, v := range b.Views {
		by[v.Name] = v.Filters.And
	}
	quick, design := by[viewmodel.SectionQuick], by[viewmodel.SectionDesign]
	shared := append([]string{viewed}, waiting()...)
	n := len(shared)
	if len(quick) != n+1 || len(design) != n+1 || !slices.Equal(quick[:n], design[:n]) || !slices.Equal(quick[:n], shared) {
		t.Fatalf("the views do not share the waiting filter:\nquick %v\ndesign %v", quick, design)
	}
	if quick[n] != "!"+design[n] {
		t.Errorf("quick is %q, want the negation of design's %q", quick[n], design[n])
	}
	for _, want := range []string{`tier == "design"`, `tier == "architecture"`, `phase == "stuck"`, `summary.startsWith("stuck:")`} {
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
		`if(state == "IN_REVIEW" && pr.isEmpty() == false || `, `, "🔍 review", if(`, `if(kind == "ritual", link(run, "🔁 ritual")`, `blocked == true`, `"⤴ jump"`, `"▶ " + route`, `"💬 discuss"`,
	} {
		if !strings.Contains(f, want) {
			t.Errorf("action formula lacks %s: %s", want, f)
		}
	}
}

// A stopped run's row links its choices, each where record.Choices has it, and never jumps.
func TestChoiceFormulas(t *testing.T) {
	t.Parallel()
	const refusal = `(state == "WAITING" && (phase == "refused" || (phase.isEmpty() && publish == "refused")) && ws.isEmpty() == false)`
	const gates = `(gate == "deny" || gate == "size" || gate == "review" || (phase.isEmpty() && publish == "refused" && ` +
		`(summary.isEmpty() == false && (summary.startsWith("publish refused: deny: ") || summary.startsWith("publish refused: size: ") || summary.startsWith("publish refused: review: ")))))`
	if f, want := sendBack(), `if(run.isEmpty() || !(`+refusal+` && `+gates+`), "", link(run + "--send-back", "↩ send back"))`; f != want {
		t.Errorf("send back:\n%s\nwant\n%s", f, want)
	}
	if f, want := action(), `if(`+refusal+` && !`+gates+`, link(run + "--send-back", "↩ send back"), link(run, `; !strings.Contains(f, want) {
		t.Errorf("action:\n%s\nlacks\n%s", f, want)
	}
	if f, want := ask(), `if(`+refusal+`, if(refusal.isEmpty(), if(`+gates+`, "Review it before it is published, or send it back", "Send it back") + ". " + if(summary.isEmpty(), "", summary), `; !strings.HasPrefix(f, want) {
		t.Errorf("ask:\n%s\nlacks\n%s", f, want)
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
	if err := yaml.Unmarshal(Base(config.Defaults()), &b); err != nil {
		t.Fatal(err)
	}
	for _, v := range b.Views[:len(viewmodel.PageSections)] {
		cols := []string{record.KeyRepo, formulaAction, formulaModel, formulaAge}
		if v.Name == viewmodel.SectionWaiting {
			cols = []string{formulaWait, formulaSendBack, record.KeyTitle, record.KeyRepo, formulaAsk, formulaAge}
		}
		for _, col := range cols {
			if !slices.Contains(v.Order, col) {
				t.Errorf("%s lacks %s: %v", v.Name, col, v.Order)
			}
		}
		if slices.Contains(v.Order, record.KeyRun) {
			t.Errorf("%s shows the raw run URL", v.Name)
		}
		if slices.Contains(v.Order, record.KeyModel) {
			t.Errorf("%s shows the raw model property", v.Name)
		}
	}
}

// TestModelFormulaMatchesAboveMinimum evaluates the generated Bases `model` formula across
// configs and (tier, model) pairs and verifies it agrees with AboveMinimum, leaves empty
// models blank, leaves unknown models unmarked, and emits clean syntax when no model can
// rank above any tier's minimum.
func TestModelFormulaMatchesAboveMinimum(t *testing.T) {
	t.Parallel()
	configs := map[string]struct {
		cfg    config.Config
		tiers  []string
		models []string
		exact  string // when non-empty, exact expected formula string
	}{
		"defaults": {
			cfg:    config.Defaults(),
			tiers:  []string{"", "basic-implementation"},
			models: []string{"", config.DefaultModel, "unknown"},
			exact:  `if(model.isEmpty(), "", model)`,
		},
		"empty": {
			cfg:    config.Config{},
			tiers:  []string{"", "basic-implementation"},
			models: []string{"", "opus"},
			exact:  `if(model.isEmpty(), "", model)`,
		},
		"adr 0024": {
			cfg: config.Config{
				Models: []config.Model{{Name: "gemini-carbon"}, {Name: "opus-high"}},
				TierMinimum: map[string]string{
					config.DefaultTier:     "opus-high",
					"basic-implementation": "gemini-carbon",
					"refactoring":          "gemini-carbon",
				},
			},
			tiers:  []string{"", "basic-implementation", "refactoring", "complex-implementation", "default"},
			models: []string{"", "gemini-carbon", "opus-high", "old-model"},
		},
		"three-tier ladder": {
			cfg: config.Config{
				Models: []config.Model{{Name: "haiku"}, {Name: "sonnet"}, {Name: "opus"}},
				TierMinimum: map[string]string{
					config.DefaultTier:     "sonnet",
					"basic-implementation": "haiku",
					"architecture":         "opus",
					"design":               "opus",
					"troubleshooting":      "sonnet",
				},
			},
			tiers:  []string{"", "basic-implementation", "architecture", "design", "troubleshooting", "quick-fix", "default"},
			models: []string{"", "haiku", "sonnet", "opus", "retired"},
		},
		"default below top, no overrides": {
			cfg: config.Config{
				Models:      []config.Model{{Name: "haiku"}, {Name: "opus"}},
				TierMinimum: map[string]string{config.DefaultTier: "haiku"},
			},
			tiers:  []string{"", "basic-implementation"},
			models: []string{"", "haiku", "opus", "retired"},
		},
		"missing default key": {
			cfg: config.Config{
				Models:      []config.Model{{Name: "haiku"}, {Name: "opus"}},
				TierMinimum: map[string]string{"basic-implementation": "haiku"},
			},
			tiers:  []string{"", "basic-implementation", "quick-fix"},
			models: []string{"", "haiku", "opus", "retired"},
		},
	}

	for name, tc := range configs {
		raw := Base(tc.cfg)
		// Base is deterministic even when TierMinimum has multiple keys.
		for range 5 {
			if again := Base(tc.cfg); !bytes.Equal(raw, again) {
				t.Fatalf("%s: Base output is not deterministic", name)
			}
		}
		var b struct {
			Formulas map[string]string
		}
		if err := yaml.Unmarshal(raw, &b); err != nil {
			t.Fatalf("%s: unmarshal base: %v", name, err)
		}
		expr := b.Formulas[modelFormula]
		if expr == "" {
			t.Fatalf("%s: missing %q formula", name, modelFormula)
		}
		formula, err := basestest.Parse(expr)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if tc.exact != "" && expr != tc.exact {
			t.Errorf("%s: formula = %q, want %q", name, expr, tc.exact)
		}
		for _, tier := range tc.tiers {
			for _, model := range tc.models {
				got, err := formula.Eval(basestest.Env{File: basestest.Note{Props: map[string]any{record.KeyTier: tier, record.KeyModel: model}}})
				if err != nil {
					t.Fatalf("%s (%q, %q): eval %q: %v", name, tier, model, expr, err)
				}
				want := model
				if viewmodel.AboveMinimum(tc.cfg, tier, model) {
					want = AboveMark + model
				}
				if got != want {
					t.Errorf("%s (tier=%q, model=%q): formula gave %q, want %q (expr: %s)", name, tier, model, got, want, expr)
				}
			}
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
	if strings.Index(page, PulseStart) > strings.Index(page, "## "+viewmodel.PageSections[0]) {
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
