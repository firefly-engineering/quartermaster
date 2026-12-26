package dashboard

import (
	"bytes"
	"embed"
	"flag"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"

	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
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
	record.KeyWS, record.KeyModel, record.KeyHarness, record.KeyReport, record.KeyPhase, record.KeyStage, record.KeyOldPublish,
	record.KeyBranch, record.KeyForced, record.KeyGate, record.KeyBlocked, record.KeySince, record.KeyCreated, record.KeyClosed, record.KeyChanged, record.KeyDone,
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
	fallback := `summary.isEmpty() == false, summary, if(` + blocked() + `, "` + askBlocked + `", if(` + waitsByKind() + `, kind, "")))`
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
		want := slices.Concat(Views, note.DaySections)
		if len(b.Views) != len(want) {
			t.Fatalf("%s: %d views, want %d", cfgName, len(b.Views), len(want))
		}
		check := func(where, expr string) {
			t.Helper()
			for _, name := range properties(strings.ReplaceAll(expr, thisDate, "file")) {
				if !slices.Contains(schema, name) && name != "file" && name != "formula" && name != "link" && name != "if" && name != "properties" && name != "date" && name != "relative" && name != "mtime" {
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
			if v.Name != ViewNext && len(v.Sort) != 0 {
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
	v := b.Views[slices.Index(Views, ViewNext)]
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

func TestRank(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		r    record.Record
		want int
	}{
		"in review, no next":        {record.Record{State: note.InReview}, RankReview},
		"in review, pinned":         {record.Record{State: note.InReview, Next: 1, AgentRun: record.AgentRun{Phase: record.PhaseQuestion}}, RankReview},
		"question":                  {record.Record{State: note.Waiting, AgentRun: record.AgentRun{Phase: record.PhaseQuestion}}, RankAsked},
		"stuck":                     {record.Record{State: note.Waiting, AgentRun: record.AgentRun{Phase: record.PhaseStuck}}, RankAsked},
		"stalled":                   {record.Record{State: note.Waiting, AgentRun: record.AgentRun{Phase: record.PhaseStalled}}, RankAsked},
		"exited":                    {record.Record{State: note.Waiting, AgentRun: record.AgentRun{Phase: record.PhaseExited}}, RankAsked},
		"decision":                  {record.Record{State: note.Waiting, Kind: record.KindDecision}, RankDecision},
		"triage":                    {record.Record{State: note.Todo, Kind: record.KindTriage}, RankDecision},
		"pinned":                    {record.Record{State: note.Todo, Next: 3}, RankPinned},
		"plain":                     {record.Record{State: note.Todo, Kind: record.KindIssue, Summary: "queued"}, NotRanked},
		"action kind is not ranked": {record.Record{State: note.Waiting, Kind: record.KindAction}, NotRanked},
		"done and pinned":           {record.Record{State: note.Done, Next: 1}, NotRanked},
		"dropped in review":         {record.Record{State: note.Dropped, AgentRun: record.AgentRun{Phase: record.PhaseStuck}}, NotRanked},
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
		{State: note.Waiting, AgentRun: record.AgentRun{Phase: record.PhaseQuestion}}, {State: note.Waiting, Kind: record.KindDecision}, {State: note.Todo, Next: 1},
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
		tier  string
		phase record.Phase
		want  bool
	}{
		"design":       {"design", "", true},
		"architecture": {"architecture", record.PhaseQuestion, true},
		"stuck":        {"", record.PhaseStuck, true},
		"stuck, tier":  {"quick-fix", record.PhaseStuck, true},
		"question":     {"", record.PhaseQuestion, false},
		"no tier":      {"", "", false},
		"other tier":   {"complex-implementation", record.PhaseStalled, false},
	} {
		if got := Deep(tc.tier, tc.phase); got != tc.want {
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
	if err := yaml.Unmarshal(Base(config.Defaults()), &b); err != nil {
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
		`if(state == "IN_REVIEW", "🔍 review"`, `blocked == true`, `"⤴ jump"`, `"▶ " + route`, `"💬 discuss"`,
	} {
		if !strings.Contains(f, want) {
			t.Errorf("action formula lacks %s: %s", want, f)
		}
	}
}

// A refused run's row links its two choices, each where record.Choices has it, and never jumps.
func TestChoiceFormulas(t *testing.T) {
	t.Parallel()
	const refusal = `(state == "WAITING" && (phase == "refused" || publish == "refused") && ws.isEmpty() == false)`
	const gates = `(gate == "deny" || gate == "size" || gate == "review")`
	if f, want := publishAnyway(), `if(run.isEmpty() || !(`+refusal+` && `+gates+`), "", link(run + "--publish-anyway", "⏫ publish anyway"))`; f != want {
		t.Errorf("publish anyway:\n%s\nwant\n%s", f, want)
	}
	if f, want := action(), `if(`+refusal+`, link(run + "--send-back", "↩ send back"), link(run, `; !strings.Contains(f, want) {
		t.Errorf("action:\n%s\nlacks\n%s", f, want)
	}
	if f, want := ask(), `if(`+refusal+`, "Send it back" + if(`+gates+`, ", or publish it anyway", "") + ". " + summary, `; !strings.HasPrefix(f, want) {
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
	for _, v := range b.Views[:len(Views)] {
		cols := []string{record.KeyRepo, formulaAction, formulaModel, formulaAge}
		if v.Name == ViewWaiting {
			cols = []string{formulaWait, formulaPublish, record.KeyTitle, record.KeyRepo, formulaAsk, formulaAge}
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

func TestAboveMinimum(t *testing.T) {
	t.Parallel()
	ladder := config.Config{
		Models: []config.Model{{Name: "haiku"}, {Name: "sonnet"}, {Name: "opus"}},
		TierMinimum: map[string]string{
			config.DefaultTier:     "sonnet",
			"basic-implementation": "haiku",
			"architecture":         "opus",
		},
	}
	for name, tc := range map[string]struct {
		cfg         config.Config
		tier, model string
		want        bool
	}{
		"at minimum":           {ladder, "basic-implementation", "haiku", false},
		"above minimum":        {ladder, "basic-implementation", "sonnet", true},
		"well above minimum":   {ladder, "basic-implementation", "opus", true},
		"below minimum":        {ladder, "architecture", "sonnet", false},
		"at top minimum":       {ladder, "architecture", "opus", false},
		"no model":             {ladder, "basic-implementation", "", false},
		"unknown model":        {ladder, "basic-implementation", "retired-model", false},
		"empty tier at min":    {ladder, "", "sonnet", false},
		"empty tier above min": {ladder, "", "opus", true},
		"empty tier below min": {ladder, "", "haiku", false},
		"unlisted tier at min": {ladder, "quick-fix", "sonnet", false},
		"unlisted tier above":  {ladder, "quick-fix", "opus", true},
		"default config":       {config.Defaults(), "basic-implementation", config.DefaultModel, false},
		"empty config":         {config.Config{}, "basic-implementation", "opus", false},
		"unknown tier minimum": {
			config.Config{
				Models:      []config.Model{{Name: "haiku"}, {Name: "opus"}},
				TierMinimum: map[string]string{config.DefaultTier: "gone"},
			},
			"basic-implementation", "opus", false,
		},
		"missing default key, explicit tier": {
			config.Config{
				Models:      []config.Model{{Name: "haiku"}, {Name: "opus"}},
				TierMinimum: map[string]string{"basic-implementation": "haiku"},
			},
			"basic-implementation", "opus", true,
		},
		"missing default key, unlisted tier": {
			config.Config{
				Models:      []config.Model{{Name: "haiku"}, {Name: "opus"}},
				TierMinimum: map[string]string{"basic-implementation": "haiku"},
			},
			"quick-fix", "opus", false,
		},
	} {
		if got := AboveMinimum(tc.cfg, tc.tier, tc.model); got != tc.want {
			t.Errorf("%s: AboveMinimum(%q, %q) = %v, want %v", name, tc.tier, tc.model, got, tc.want)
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
		if tc.exact != "" && expr != tc.exact {
			t.Errorf("%s: formula = %q, want %q", name, expr, tc.exact)
		}
		for _, tier := range tc.tiers {
			for _, model := range tc.models {
				got, err := evalBasesExpr(expr, map[string]string{record.KeyTier: tier, record.KeyModel: model})
				if err != nil {
					t.Fatalf("%s (%q, %q): eval %q: %v", name, tier, model, expr, err)
				}
				want := model
				if AboveMinimum(tc.cfg, tier, model) {
					want = AboveMark + model
				}
				if got != want {
					t.Errorf("%s (tier=%q, model=%q): formula gave %q, want %q (expr: %s)", name, tier, model, got, want, expr)
				}
			}
		}
	}
}

// evalBasesExpr evaluates the Obsidian Bases formula subset used by the model formula
// (if, ==, ||, +, .isEmpty(), string literals, and property identifiers) so tests prove the
// generated formula agrees with AboveMinimum.
func evalBasesExpr(src string, props map[string]string) (string, error) {
	p := &exprParser{src: src, props: props}
	v, err := p.parseOr()
	if err != nil {
		return "", err
	}
	p.skipWS()
	if p.pos != len(p.src) {
		return "", &exprErr{p.pos, "trailing input: " + p.src[p.pos:]}
	}
	s, ok := v.(string)
	if !ok {
		return "", &exprErr{0, "result is not a string"}
	}
	return s, nil
}

type exprErr struct {
	pos int
	msg string
}

func (e *exprErr) Error() string { return e.msg }

type exprParser struct {
	src   string
	pos   int
	props map[string]string
}

func (p *exprParser) skipWS() {
	for p.pos < len(p.src) && (p.src[p.pos] == ' ' || p.src[p.pos] == '\t' || p.src[p.pos] == '\n') {
		p.pos++
	}
}

func (p *exprParser) peek(s string) bool {
	p.skipWS()
	return strings.HasPrefix(p.src[p.pos:], s)
}

func (p *exprParser) eat(s string) bool {
	if p.peek(s) {
		p.pos += len(s)
		return true
	}
	return false
}

func (p *exprParser) parseOr() (any, error) {
	left, err := p.parseEq()
	if err != nil {
		return nil, err
	}
	for p.eat("||") {
		right, err := p.parseEq()
		if err != nil {
			return nil, err
		}
		lb, lok := left.(bool)
		rb, rok := right.(bool)
		if !lok || !rok {
			return nil, &exprErr{p.pos, "|| expects booleans"}
		}
		left = lb || rb
	}
	return left, nil
}

func (p *exprParser) parseEq() (any, error) {
	left, err := p.parseAdd()
	if err != nil {
		return nil, err
	}
	if p.eat("==") {
		right, err := p.parseAdd()
		if err != nil {
			return nil, err
		}
		return left == right, nil
	}
	return left, nil
}

func (p *exprParser) parseAdd() (any, error) {
	left, err := p.parsePrimary()
	if err != nil {
		return nil, err
	}
	for p.eat("+") {
		right, err := p.parsePrimary()
		if err != nil {
			return nil, err
		}
		ls, lok := left.(string)
		rs, rok := right.(string)
		if !lok || !rok {
			return nil, &exprErr{p.pos, "+ expects strings"}
		}
		left = ls + rs
	}
	return left, nil
}

func (p *exprParser) parsePrimary() (any, error) {
	p.skipWS()
	if p.pos >= len(p.src) {
		return nil, &exprErr{p.pos, "unexpected end of expression"}
	}
	if p.src[p.pos] == '"' {
		return p.parseString()
	}
	if p.eat("(") {
		v, err := p.parseOr()
		if err != nil {
			return nil, err
		}
		if !p.eat(")") {
			return nil, &exprErr{p.pos, "missing )"}
		}
		return v, nil
	}
	start := p.pos
	for p.pos < len(p.src) && (p.src[p.pos] == '_' || p.src[p.pos] >= 'a' && p.src[p.pos] <= 'z' ||
		p.src[p.pos] >= 'A' && p.src[p.pos] <= 'Z' || p.src[p.pos] >= '0' && p.src[p.pos] <= '9') {
		p.pos++
	}
	ident := p.src[start:p.pos]
	if ident == "" {
		return nil, &exprErr{p.pos, "unexpected char: " + p.src[p.pos:p.pos+1]}
	}
	if ident == "if" && p.eat("(") {
		cond, err := p.parseOr()
		if err != nil {
			return nil, err
		}
		if !p.eat(",") {
			return nil, &exprErr{p.pos, "if: missing first comma"}
		}
		thenVal, err := p.parseOr()
		if err != nil {
			return nil, err
		}
		if !p.eat(",") {
			return nil, &exprErr{p.pos, "if: missing second comma"}
		}
		elseVal, err := p.parseOr()
		if err != nil {
			return nil, err
		}
		if !p.eat(")") {
			return nil, &exprErr{p.pos, "if: missing )"}
		}
		b, ok := cond.(bool)
		if !ok {
			return nil, &exprErr{p.pos, "if: condition is not bool"}
		}
		if b {
			return thenVal, nil
		}
		return elseVal, nil
	}
	val := p.props[ident]
	if p.eat(".isEmpty()") {
		return val == "", nil
	}
	return val, nil
}

func (p *exprParser) parseString() (string, error) {
	start := p.pos
	p.pos++ // opening quote
	for p.pos < len(p.src) {
		c := p.src[p.pos]
		p.pos++
		if c == '"' {
			return strconv.Unquote(p.src[start:p.pos])
		}
		if c == '\\' && p.pos < len(p.src) {
			p.pos++
		}
	}
	return "", &exprErr{p.pos, "unterminated string"}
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
