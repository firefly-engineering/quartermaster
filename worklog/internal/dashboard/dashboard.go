// Package dashboard generates the vault's dashboard (ADR 0021): `Work items.base`, the Bases
// views over the records in `items/`, and `Dashboard.md`, the static note that embeds them.
// Both are generated from the record package's own keys and the note package's own states and
// icons, so a renamed key or icon cannot leave the views behind. The syntax is Obsidian's:
// https://obsidian.md/help/bases/syntax.
package dashboard

import (
	"bytes"
	"fmt"
	"strings"

	"go.yaml.in/yaml/v3"

	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
)

// File names, relative to the vault root: the folder Obsidian opens, beside the dated notes.
const (
	BaseFile = "Work items.base"
	PageFile = "Dashboard.md"
)

// The views, by name: the headings of the page and the `#` of each embed.
const (
	ViewNext       = "Next"
	ViewWaiting    = "Waiting on you"
	ViewInProgress = "In progress"
	ViewInReview   = "In review"
	ViewQueue      = "Agent queue"
	ViewBacklog    = "Backlog"
)

// Views lists the views in the order the page shows them.
var Views = []string{ViewNext, ViewWaiting, ViewInProgress, ViewInReview, ViewQueue, ViewBacklog}

// The kinds of record that wait on the developer whatever their summary: a view filters on the
// record's `kind` property, never on its file name.
var waitingKinds = []record.Kind{
	record.KindDecision, record.KindTriage, record.KindAction, record.KindRitual, record.KindEvent,
}

// Bases' own names: the file properties and the formula namespace.
const (
	iconFormula = "icon"
	formulaIcon = "formula." + iconFormula
	sortAsc     = "ASC"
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
	Order   []string `yaml:"order,flow"`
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

// waiting is the filter of *Waiting on you*: a record that asks something of the developer, by
// its summary or by its kind, not finished.
func waiting() []string {
	var asked, kinds []string
	for _, p := range []string{"question:", "stuck:", "stalled:"} {
		asked = append(asked, fmt.Sprintf("%s.startsWith(%q)", record.KeySummary, p))
	}
	for _, k := range waitingKinds {
		kinds = append(kinds, fmt.Sprintf("%s == %q", record.KeyKind, k))
	}
	return append(open(), fmt.Sprintf("((%s && (%s)) || %s)",
		is(record.KeyState, note.Waiting), strings.Join(asked, " || "), strings.Join(kinds, " || ")))
}

func build() base {
	cols := []string{formulaIcon, record.KeyTitle, record.KeyRun, record.KeySummary, record.KeyPR}
	table := func(name string, and ...string) view {
		return view{Type: "table", Name: name, Filters: &filter{And: and}, Order: cols}
	}
	next := table(ViewNext, record.KeyNext+".isEmpty() == false", isNot(record.KeyState, note.Done), isNot(record.KeyState, note.Dropped))
	next.Sort = []sort{{Property: record.KeyNext, Direction: sortAsc}}
	next.Order = []string{formulaIcon, record.KeyTitle, record.KeyRun, record.KeySummary, record.KeyNext}
	backlog := table(ViewBacklog, open()...)
	backlog.GroupBy = &groupBy{Property: record.KeyRepo, Direction: sortAsc}
	return base{
		Filters:  filter{And: []string{fmt.Sprintf("file.inFolder(%q)", record.Dir)}},
		Formulas: map[string]string{iconFormula: icon()},
		Views: []view{
			next,
			table(ViewWaiting, waiting()...),
			table(ViewInProgress, is(record.KeyState, note.InProgress)),
			table(ViewInReview, is(record.KeyState, note.InReview)),
			table(ViewQueue, fmt.Sprintf("%s == %q", record.KeyKind, record.KindIssue), is(record.KeyState, note.Todo),
				record.KeyRoute+".isEmpty() == false"),
			backlog,
		},
	}
}

// Base is the content of Work items.base.
func Base() []byte {
	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(build()); err != nil {
		panic("dashboard: " + err.Error()) // the types above always encode
	}
	_ = enc.Close()
	return buf.Bytes()
}

// Page is the content of Dashboard.md: a heading and an embed for each view.
func Page() []byte {
	var b strings.Builder
	b.WriteString("# Dashboard\n")
	for _, v := range Views {
		fmt.Fprintf(&b, "\n## %s\n\n![[%s#%s]]\n", v, BaseFile, v)
	}
	return []byte(b.String())
}
