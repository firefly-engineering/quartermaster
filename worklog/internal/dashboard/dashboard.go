// Package dashboard generates the vault's dashboard (ADR 0021): `Work items.base`, the Bases
// views over the records in `items/`, `Dashboard.md`, the note that embeds them, and the CSS
// snippet that styles it (SnippetFile).
// Both are generated from the record package's own keys and the note package's own states and
// icons, so a renamed key or icon cannot leave the views behind. The syntax is Obsidian's:
// https://obsidian.md/help/bases/syntax.
package dashboard

import (
	"bytes"
	"fmt"
	"maps"
	"slices"
	"strings"

	"go.yaml.in/yaml/v3"

	"github.com/firefly-engineering/quartermaster/internal/vocab"
	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
	"github.com/firefly-engineering/quartermaster/worklog/internal/publish"
	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
)

// File names, relative to the vault root: the folder Obsidian opens, beside the dated notes.
const (
	BaseFile = "Work items.base"
	PageFile = "Dashboard.md"

	// SnippetFile is the CSS snippet, the developer enables it once in Obsidian (Settings,
	// Appearance, CSS snippets).
	SnippetFile = ".obsidian/snippets/quartermaster-dashboard.css"
)

// The views, by name: the headings of the page and the `#` of each embed.
const (
	ViewWaiting    = "Waiting on you"
	ViewNext       = "Next"
	ViewQuick      = "Quick feedback"
	ViewDesign     = "Design session"
	ViewInProgress = "In progress"
	ViewInReview   = "In review"
	ViewQueue      = "Agent queue"
	ViewBacklog    = "Backlog"
)

// The views a day's note embeds, named as its sections. Each shows the records of the embedding
// note's `date`, so the page, which has none, does not embed them.
const (
	ViewLanded = note.LandedSection
	ViewOpened = note.OpenedSection
	ViewMoving = note.MovingSection
)

// Views lists the views of the page in the order it shows them.
var Views = []string{ViewWaiting, ViewNext, ViewQuick, ViewDesign, ViewInProgress, ViewInReview, ViewQueue, ViewBacklog}

// nextLimit caps *Next*: the page answers "what first", not "everything".
const nextLimit = 20

// The kinds of record that wait on the developer whatever their summary: a view filters on the
// record's `kind` property, never on its file name.
var waitingKinds = []record.Kind{
	record.KindDecision, record.KindTriage, record.KindAction, record.KindRitual, record.KindEvent,
}

// Bases' own names: the file properties and the formula namespace.
const (
	iconFormula   = "icon"
	actionFormula = "action"
	rankFormula   = "rank"
	prFormula     = "pr"
	modelFormula  = "model"
	ageFormula    = "age"
	askFormula    = "ask"
	// waitingActionFormula is the action column of *Waiting on you*: the action under its own
	// name, so adding the view to an edited base does not depend on that base's `action`.
	waitingActionFormula = "waiting_action"
	// publishAnywayFormula is the second choice of a refused run, beside the action, its first.
	publishAnywayFormula = "publish_anyway"
	// The day views' own columns, under their own names for the same reason.
	dayItemFormula    = "day_item"
	dayPRFormula      = "day_pr"
	dayDroppedFormula = "day_dropped"
	dayWhyFormula     = "day_why"
	formulaPrefix     = "formula."
	formulaIcon       = formulaPrefix + iconFormula
	formulaAction     = formulaPrefix + actionFormula
	formulaRank       = formulaPrefix + rankFormula
	formulaPR         = formulaPrefix + prFormula
	formulaModel      = formulaPrefix + modelFormula
	formulaAge        = formulaPrefix + ageFormula
	formulaAsk        = formulaPrefix + askFormula
	formulaWait       = formulaPrefix + waitingActionFormula
	formulaPublish    = formulaPrefix + publishAnywayFormula
	formulaDayItem    = formulaPrefix + dayItemFormula
	formulaDayPR      = formulaPrefix + dayPRFormula
	formulaDayDropped = formulaPrefix + dayDroppedFormula
	formulaDayWhy     = formulaPrefix + dayWhyFormula
	notePrefix        = "note."
	sortAsc           = "ASC"
)

// The action labels: the arrow-style text of the link a record's `run` URL is shown as.
const (
	labelReview  = "🔍 review"
	labelRoute   = "▶ "
	labelDiscuss = "💬 discuss"
	labelPR      = "🔗 PR"
	labelJump    = "⤴ jump"

	iconSendBack = "↩ "
	iconPublish  = "⏫ "
)

type base struct {
	Filters  filter            `yaml:"filters"`
	Formulas map[string]string `yaml:"formulas"`
	Views    []view            `yaml:"views"`
}

type filter struct {
	And []string `yaml:"and"`
}

type view struct {
	Type    string   `yaml:"type"`
	Name    string   `yaml:"name"`
	Filters *filter  `yaml:"filters,omitempty"`
	GroupBy *groupBy `yaml:"groupBy,omitempty"`
	Sort    []sort   `yaml:"sort,omitempty"`
	Limit   int      `yaml:"limit,omitempty"`
	Order   []string `yaml:"order,flow"`
	// ColumnSize is how Obsidian stores column widths, by `note.<key>` or `formula.<name>`.
	ColumnSize map[string]int `yaml:"columnSize,omitempty"`
}

type groupBy struct {
	Property  string `yaml:"property"`
	Direction string `yaml:"direction"`
}

// sort is how Obsidian stores a view's sort: `sort: [{property, direction}]`.
type sort struct {
	Property  string `yaml:"property"`
	Direction string `yaml:"direction"`
}

func is(key string, s note.State) string { return fmt.Sprintf("%s == %q", key, s) }
func isNot(key string, s note.State) string {
	return fmt.Sprintf("%s != %q", key, s)
}

// open is the filter of a record that is not finished.
func open() []string {
	return []string{isNot(record.KeyState, note.Done), isNot(record.KeyState, note.Dropped)}
}

// icon is the formula giving a record's state icon, from the notes' own table.
func icon() string {
	var b strings.Builder
	states := []note.State{note.Todo, note.InProgress, note.InReview, note.Waiting, note.Done}
	for _, s := range states {
		fmt.Fprintf(&b, "if(%s, %q, ", is(record.KeyState, s), string(s.Icon()))
	}
	fmt.Fprintf(&b, "%q%s", string(note.Dropped.Icon()), strings.Repeat(")", len(states)))
	return b.String()
}

// startsWithAny is the expression for a summary that starts with one of prefixes. A record
// with no summary is guarded out first.
func startsWithAny(prefixes []string) string {
	var or []string
	for _, p := range prefixes {
		or = append(or, fmt.Sprintf("%s.startsWith(%q)", record.KeySummary, p))
	}
	return fmt.Sprintf("(%s.isEmpty() == false && (%s))", record.KeySummary, strings.Join(or, " || "))
}

// phased is the expression for a record in one of phases, or, for a WAITING one not written
// since the phase was a key, with a summary starting with one of prefixes.
func phased(phases []record.Phase, prefixes []string) string {
	var or []string
	for _, p := range phases {
		or = append(or, fmt.Sprintf("%s == %q", record.KeyPhase, p))
	}
	return fmt.Sprintf("(%s || (%s && %s.isEmpty() && %s.isEmpty() && %s))", strings.Join(or, " || "),
		is(record.KeyState, note.Waiting), record.KeyPhase, record.KeyOldPublish, startsWithAny(prefixes))
}

// asked is the expression of record.Phase.Asks.
func asked() string {
	var phases []record.Phase
	for _, p := range vocab.Phases() {
		if p.Asks() {
			phases = append(phases, p)
		}
	}
	return phased(phases, record.AskedPrefixes)
}

// deep is the expression of Deep: a design tier, or a worker that is stuck.
func deep() string {
	var or []string
	for _, t := range DeepTiers {
		or = append(or, fmt.Sprintf("%s == %q", record.KeyTier, t))
	}
	return "(" + strings.Join(append(or, phased([]record.Phase{DeepPhase}, []string{record.StuckPrefix})), " || ") + ")"
}

// waiting is the filter of what waits on the developer: a record that asks something of them,
// by its phase or by its kind, not finished. *Quick feedback* and *Design session* split it
// by Deep.
func waiting() []string {
	return append(open(), fmt.Sprintf("((%s && %s) || %s)",
		is(record.KeyState, note.Waiting), asked(), waitsByKind()))
}

// waitsByKind is the expression for a record of waitingKinds.
func waitsByKind() string {
	var kinds []string
	for _, k := range waitingKinds {
		kinds = append(kinds, fmt.Sprintf("%s == %q", record.KeyKind, k))
	}
	return strings.Join(kinds, " || ")
}

// action is the formula of the action column: nothing for a finished record or one with no
// `run`, else the `run` URL as a link whose label says what clicking does. A refused run's is
// the choice to send it back.
func action() string {
	label := fmt.Sprintf("if(%s, %q, if(%s, %q, if(%s.isEmpty() == false, %q + %s, %q)))",
		jumps(), labelJump, is(record.KeyState, note.InReview), labelReview, record.KeyRoute, labelRoute, record.KeyRoute, labelDiscuss)
	return fmt.Sprintf("if(%s.isEmpty() || %s || %s, \"\", if(%s, %s, link(%s, %s)))",
		record.KeyRun, is(record.KeyState, note.Done), is(record.KeyState, note.Dropped),
		chooses(), choiceLink(record.ChoiceSendBack, iconSendBack), record.KeyRun, label)
}

// chooses is the Bases twin of a record that has record.Choices.
func chooses() string {
	return fmt.Sprintf("(%s && %s && %s.isEmpty() == false)", is(record.KeyState, note.Waiting), refused(), record.KeyWS)
}

// forceable is the Bases twin of publish.Forceable, of the record's gate.
func forceable() string {
	var or []string
	for _, g := range publish.ForceGates {
		or = append(or, fmt.Sprintf("%s == %q", record.KeyGate, g))
	}
	return "(" + strings.Join(or, " || ") + ")"
}

// choiceLink is the link that makes choice c of a refused run: the record's `run` URL ends with
// its id (note.RunURL), which the choice follows.
func choiceLink(c record.Choice, icon string) string {
	return fmt.Sprintf("link(%s + %q, %q)", record.KeyRun, c.Suffix(), icon+c.Label())
}

// publishAnyway is the formula of a refused run's second choice, "" where --force passes nothing.
func publishAnyway() string {
	return fmt.Sprintf("if(%s.isEmpty() || !(%s && %s), \"\", %s)",
		record.KeyRun, chooses(), forceable(), choiceLink(record.ChoicePublish, iconPublish))
}

// asks and blocked are the two ways a record waits on the developer, the parts of
// record.WaitsOnDeveloper: by its phase, or by its pane.
func asks() string {
	return fmt.Sprintf("((%s && %s) || %s)", is(record.KeyState, note.Waiting), asked(), refused())
}

func blocked() string { return record.KeyBlocked + " == true" }

func refused() string {
	// The old key too: a record not written since the phase replaced it has only that.
	// Its value for a refusal was the phase's name.
	return fmt.Sprintf("(%s == %q || %s == %q)", record.KeyPhase, record.PhaseRefused, record.KeyOldPublish, record.PhaseRefused)
}

// jumps is the Bases twin of record.JumpsToPane, for an open record.
func jumps() string {
	return fmt.Sprintf("(%s.isEmpty() == false && %s && !%s)", record.KeyPane, blocked(), refused())
}

// askBlocked is what a row asks when only its pane says it waits.
const askBlocked = "its agent waits at a prompt"

// What a refused run's row asks, before its summary, which names the gate and what it refused.
const (
	askSendBack = "Send it back"
	askPublish  = ", or publish it anyway"
)

// ask is what a row of *Waiting on you* asks: the summary in full, after the choices of a refused
// run, or askBlocked.
func ask() string {
	return fmt.Sprintf("if(%s, %q + if(%s, %q, \"\") + \". \" + %s, if(%s, %s, %q))",
		chooses(), askSendBack, forceable(), askPublish, record.KeySummary, asks(), record.KeySummary, askBlocked)
}

// age is how long ago a record started to wait. A waiting record or an event written before
// `waiting_since` existed counts from its file's last change.
func age() string {
	return fmt.Sprintf("if(%[1]s.isEmpty() == false, date(%[1]s).relative(), if(%[2]s == %[3]q || %[4]s || %[5]s, file.mtime.relative(), \"\"))",
		record.KeySince, record.KeyKind, record.KindEvent, is(record.KeyState, note.Waiting), blocked())
}

// prLink is the formula showing a record's `pr` as a link: Bases renders a text property as a link
// only when it is one whole URL, so a URL gets link(), and `owner/repo#N` is shown as written.
func prLink() string {
	return fmt.Sprintf("if(%[1]s.isEmpty(), \"\", if(%[1]s.startsWith(\"https://\"), link(%[1]s, %[2]q), %[1]s))",
		record.KeyPR, labelPR)
}

// rank is the formula of *Next*'s rank, the twin of Rank.
func rank() string {
	var decisions []string
	for _, k := range DecisionKinds {
		decisions = append(decisions, fmt.Sprintf("%s == %q", record.KeyKind, k))
	}
	return fmt.Sprintf("if(%s || %s, %d, if(%s, %d, if(%s, %d, if(%s, %d, if(%s.isEmpty() == false, %d, %d)))))",
		is(record.KeyState, note.Done), is(record.KeyState, note.Dropped), NotRanked,
		is(record.KeyState, note.InReview), RankReview,
		asked(), RankAsked,
		strings.Join(decisions, " || "), RankDecision,
		record.KeyNext, RankPinned, NotRanked)
}

// modelDisplay is the formula of the model column, the Bases twin of AboveMinimum: empty when
// the record has no `model`, prefixed with AboveMark when `model` ranks strictly above the
// record's tier's minimum (ADR 0024), and `model` as written otherwise (at or below minimum,
// or a model no longer in config).
func modelDisplay(cfg config.Config) string {
	names, rank := modelRanks(cfg.Models)
	// cutoff is the first index in names strictly above a tier's minimum, or len(names) when
	// no configured model ranks above it (minimum at top, absent, or unknown).
	cutoff := func(minModel string) int {
		if r, ok := rank[minModel]; ok && r+1 < len(names) {
			return r + 1
		}
		return len(names)
	}
	branch := func(c int) string {
		if c >= len(names) {
			return record.KeyModel
		}
		var or []string
		for _, name := range names[c:] {
			or = append(or, fmt.Sprintf("%s == %q", record.KeyModel, name))
		}
		return fmt.Sprintf("if(%s, %q + %s, %s)", strings.Join(or, " || "), AboveMark, record.KeyModel, record.KeyModel)
	}

	defCut := cutoff(cfg.TierMinimum[config.DefaultTier])
	byCut := map[int][]string{}
	for tier, minModel := range cfg.TierMinimum {
		if tier == "" || tier == config.DefaultTier {
			continue
		}
		c := cutoff(minModel)
		if c == defCut {
			continue
		}
		byCut[c] = append(byCut[c], tier)
	}
	cuts := slices.Sorted(maps.Keys(byCut))

	expr := branch(defCut)
	for i := len(cuts) - 1; i >= 0; i-- {
		c := cuts[i]
		tiers := byCut[c]
		slices.Sort(tiers)
		var cond []string
		for _, t := range tiers {
			cond = append(cond, fmt.Sprintf("%s == %q", record.KeyTier, t))
		}
		expr = fmt.Sprintf("if(%s, %s, %s)", strings.Join(cond, " || "), branch(c), expr)
	}
	return fmt.Sprintf("if(%s.isEmpty(), \"\", %s)", record.KeyModel, expr)
}

// waitingView is *Waiting on you*: one row per agent or publish that waits on the developer. It
// shows the ask, so it has its own columns.
func waitingView() view {
	return view{
		Type: "table", Name: ViewWaiting,
		Filters: &filter{And: append(open(), notEvent(),
			fmt.Sprintf("(%s || %s)", asks(), blocked()))},
		Order: []string{formulaWait, formulaPublish, record.KeyTitle, record.KeyRepo, record.KeyStage, formulaAsk, formulaAge},
		ColumnSize: map[string]int{
			formulaWait: 130, formulaPublish: 150, notePrefix + record.KeyTitle: 320, notePrefix + record.KeyRepo: 200,
			formulaAsk: 520, formulaAge: 120, notePrefix + record.KeyStage: 90,
		},
	}
}

// thisDate is the `date` property of the note that embeds the view: `this` is the embedding file.
const thisDate = "this.date"

// notEvent is the filter that leaves out bosun's events.
func notEvent() string { return fmt.Sprintf("%s != %q", record.KeyKind, record.KindEvent) }

// onDay is the filter of a record, no event, whose date key is the embedding note's. A base opened
// by itself has no `date`, which an absent key would equal.
func onDay(key string) []string {
	return []string{thisDate + ".isEmpty() == false", key + " == " + thisDate,
		notEvent()}
}

// dayItem is a record's title as a link to it.
func dayItem() string {
	return fmt.Sprintf("if(%[1]s.isEmpty(), file.asLink(), file.asLink(%[1]s))", record.KeyTitle)
}

// dayPR is a record's `pr` as a link, `owner/repo#N` too.
func dayPR() string {
	return fmt.Sprintf("if(%[1]s.isEmpty(), \"\", link(if(%[1]s.startsWith(\"https://\"), %[1]s, \"https://github.com/\" + %[1]s.replace(\"#\", \"/pull/\")), %[2]q))",
		record.KeyPR, labelPR)
}

// dayDropped says that a record was dropped, and why.
func dayDropped() string {
	return fmt.Sprintf("if(%s, \"dropped: \" + %s, \"\")", is(record.KeyState, note.Dropped), record.KeySummary)
}

// dayWhy is why a record waits on the developer, "" for one that does not: its summary, else its
// agent's prompt, else its kind, since a triage or a manual action often has no summary.
func dayWhy() string {
	return fmt.Sprintf("if((%s || %s) && %s.isEmpty() == false, %s, if(%s, %q, if(%s, %s, \"\")))",
		asks(), waitsByKind(), record.KeySummary, record.KeySummary, blocked(), askBlocked, waitsByKind(), record.KeyKind)
}

// dayViews are the views a day's note embeds, in its sections' order.
func dayViews() []view {
	table := func(name string, and, cols []string) view {
		return view{
			Type: "table", Name: name, Filters: &filter{And: and}, Order: cols,
			GroupBy: &groupBy{Property: record.KeyRepo, Direction: sortAsc},
			ColumnSize: map[string]int{
				formulaIcon: 40, formulaDayItem: 420, formulaDayPR: 90, notePrefix + record.KeyRepo: 200,
			},
		}
	}
	landed := table(ViewLanded, append(onDay(record.KeyClosed),
		fmt.Sprintf("(%s || %s)", is(record.KeyState, note.Done), is(record.KeyState, note.Dropped))),
		[]string{formulaIcon, formulaDayItem, formulaDayPR, record.KeyRepo, formulaDayDropped})
	landed.ColumnSize[formulaDayDropped] = 420
	opened := table(ViewOpened, onDay(record.KeyCreated),
		[]string{formulaIcon, formulaDayItem, formulaDayPR, record.KeyRepo})
	// A manual action ticked in Obsidian is finished, whatever its state says (spec §4.4).
	moving := table(ViewMoving, append(append(onDay(record.KeyChanged), open()...), record.KeyDone+" != true"),
		[]string{formulaIcon, record.KeyState, formulaDayItem, formulaDayPR, record.KeyRepo, formulaDayWhy})
	moving.ColumnSize[notePrefix+record.KeyState] = 120
	moving.ColumnSize[formulaDayWhy] = 420
	return []view{landed, opened, moving}
}

func build(cfg config.Config) base {
	// The summary is plain prose (record.SetSummary): Bases would show a link inside it as raw
	// Markdown. What it linked to is in the pr and links columns.
	cols := []string{formulaIcon, formulaAction, record.KeyTitle, record.KeyRepo, record.KeyBatch, record.KeyStage, record.KeySummary, formulaPR, record.KeyLinks, formulaModel, formulaAge}
	sizes := map[string]int{
		formulaIcon: 40, formulaAction: 130, notePrefix + record.KeyTitle: 420,
		notePrefix + record.KeyRepo: 200, notePrefix + record.KeySummary: 320, formulaPR: 90,
		notePrefix + record.KeyLinks: 160, formulaModel: 140, formulaAge: 120,
		notePrefix + record.KeyStage: 90,
	}
	table := func(name string, and ...string) view {
		return view{Type: "table", Name: name, Filters: &filter{And: and}, Order: cols, ColumnSize: sizes}
	}
	next := table(ViewNext, append(open(), fmt.Sprintf("%s > %d", formulaRank, NotRanked))...)
	next.Sort = []sort{{Property: formulaRank, Direction: sortAsc}, {Property: record.KeyNext, Direction: sortAsc}}
	next.Limit = nextLimit
	backlog := table(ViewBacklog, open()...)
	backlog.GroupBy = &groupBy{Property: record.KeyRepo, Direction: sortAsc}
	return base{
		// The base's filters apply to every view: an inactive project's records are in none.
		Filters: filter{And: []string{fmt.Sprintf("file.inFolder(%q)", record.Dir), inactiveFilter()}},
		Formulas: map[string]string{
			iconFormula:   icon(),
			actionFormula: action(),
			rankFormula:   rank(),
			prFormula:     prLink(),
			modelFormula:  modelDisplay(cfg),
			ageFormula:    age(),
			askFormula:    ask(),

			waitingActionFormula: action(),
			publishAnywayFormula: publishAnyway(),

			dayItemFormula:    dayItem(),
			dayPRFormula:      dayPR(),
			dayDroppedFormula: dayDropped(),
			dayWhyFormula:     dayWhy(),
		},
		Views: append([]view{
			waitingView(),
			next,
			table(ViewQuick, append(waiting(), "!"+deep())...),
			table(ViewDesign, append(waiting(), deep())...),
			table(ViewInProgress, is(record.KeyState, note.InProgress)),
			table(ViewInReview, is(record.KeyState, note.InReview)),
			table(ViewQueue, fmt.Sprintf("(%[1]s == %[2]q || %[1]s == %[3]q)", record.KeyKind, record.KindIssue, record.KindBatch), is(record.KeyState, note.Todo),
				record.KeyRoute+".isEmpty() == false"),
			backlog,
		}, dayViews()...),
	}
}

// Base is the content of Work items.base, with the model column's mark derived from cfg's
// ranked `[[model]]` list and `[tier_minimum]` (ADR 0024).
func Base(cfg config.Config) []byte {
	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(build(cfg)); err != nil {
		panic("dashboard: " + err.Error()) // the types above always encode
	}
	_ = enc.Close()
	return buf.Bytes()
}

// PageClass is the `cssclasses` of Dashboard.md, the scope of the snippet's rules.
const PageClass = "quartermaster-dashboard"

// The markers of the pulse: the generated page leaves them, empty, at its top, and bosun
// rewrites what is between them. Page keeps what is there when it regenerates the page.
const (
	PulseStart = "<!-- pulse -->"
	PulseEnd   = "<!-- /pulse -->"
)

// Page is the content of Dashboard.md: the class that scopes the snippet, a heading, the empty
// pulse block and an embed for each view.
func Page() []byte { return PageKeeping(nil) }

// PageKeeping is Page with the pulse block of cur, the page as it is on disk, kept: the text
// between the markers is what bosun wrote there. A page with no markers, or none, gets an
// empty block.
func PageKeeping(cur []byte) []byte {
	var b strings.Builder
	fmt.Fprintf(&b, "---\ncssclasses:\n  - %s\n---\n# Dashboard\n\n%s%s%s\n", PageClass, PulseStart, pulseBody(cur), PulseEnd)
	for _, v := range Views {
		fmt.Fprintf(&b, "\n## %s\n\n![[%s#%s]]\n", v, BaseFile, v)
	}
	return []byte(b.String())
}

// pulseBody is what lies between the markers of cur, or "" when it has none.
func pulseBody(cur []byte) string {
	s := string(cur)
	i := strings.Index(s, PulseStart)
	if i < 0 {
		return ""
	}
	i += len(PulseStart)
	j := strings.Index(s[i:], PulseEnd)
	if j < 0 {
		return ""
	}
	return s[i : i+j]
}
