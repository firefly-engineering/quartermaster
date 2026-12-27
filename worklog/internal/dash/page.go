package dash

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/charmbracelet/x/ansi"

	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
	"github.com/firefly-engineering/quartermaster/worklog/internal/publish"
	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
	"github.com/firefly-engineering/quartermaster/worklog/internal/viewmodel"
)

// style is what a line is, for a terminal with colour. The text says it too: a style alone never
// carries a meaning.
type style int

const (
	plain style = iota
	heading
	dim
	alert
	chosen
)

// line is one line of a screen, with nothing in it that a terminal would obey.
type line struct {
	text  string
	style style
	row   int // the index in page.rows of the row it is of, -1 for none
}

// place is a row of a section.
type place struct {
	section string
	row     viewmodel.Row
}

// page is the dashboard as lines, and the rows among them.
type page struct {
	lines []line
	rows  []place
}

// The columns a row's lines start at.
const (
	gutter = "  "
	cursor = "> "
	indent = "     "
)

// sep separates the fields of a line.
const sep = " · "

// timeLayout is how a moment is shown.
const timeLayout = "2006-01-02 15:04 MST"

// printable is s with what it would make a terminal do as U+FFFD.
func printable(s string) string { return publish.Printable(s) }

// clean is s on one line, for a terminal, printable.
func clean(s string) string { return printable(strings.Join(strings.Fields(s), " ")) }

// fit is s cut to width cells; a width of 0 or less is no limit.
func fit(s string, width int) string {
	if width <= 0 {
		return s
	}
	return ansi.Truncate(s, width, "…")
}

// pageOf is m drawn for width cells, no limit when 0 or less.
func pageOf(m viewmodel.Model, now time.Time, width int) page {
	var p page
	add := func(st style, row int, s string) {
		p.lines = append(p.lines, line{text: fit(s, width), style: st, row: row})
	}
	for i, s := range pulseLines(m.Pulse) {
		st := plain
		if i == 0 {
			st = heading
		}
		add(st, -1, s)
	}
	for _, s := range m.Sections {
		add(plain, -1, "")
		if len(s.Rows) == 0 {
			add(heading, -1, "== "+s.Name+": none ==")
			continue
		}
		add(heading, -1, fmt.Sprintf("== %s: %d ==", s.Name, len(s.Rows)))
		for i, r := range s.Rows {
			if s.ByRepo && (i == 0 || s.Rows[i-1].Repo != r.Repo) {
				repo := clean(r.Repo)
				if repo == "" {
					repo = "no project"
				}
				add(dim, -1, "-- "+repo)
			}
			n := len(p.rows)
			p.rows = append(p.rows, place{s.Name, r})
			add(plain, n, titleLine(r, width))
			fields, text := columns(s, r, now)
			if len(fields) > 0 {
				add(dim, n, indent+strings.Join(fields, sep))
			}
			if text != "" {
				add(plain, n, indent+text)
			}
		}
	}
	return p
}

// titleLine is a row's icon and title, then the actions it offers, which a long title makes room for.
func titleLine(r viewmodel.Row, width int) string {
	title := clean(r.Title)
	if title == "" {
		title = r.ID
	}
	head := gutter + string(r.State.Icon()) + " "
	acts := actions(r)
	if acts == "" {
		return head + title
	}
	if room := width - ansi.StringWidth(head) - ansi.StringWidth(acts) - 2; width > 0 {
		title = fit(title, max(room, 1))
	}
	return head + title + "  " + acts
}

// actions are the labels of what a row offers, "" for nothing.
func actions(r viewmodel.Row) string {
	var out []string
	for _, a := range r.Actions {
		out = append(out, "["+clean(a.Label)+"]")
	}
	return strings.Join(out, " ")
}

// columns are the fields the view of s shows of r beside its title and actions, and the one that is
// prose. A field r lacks is left out. The lists are those of Obsidian's views (dashboard.Base), which
// TestFieldsAreThoseOfObsidiansViews compares with these.
func columns(s viewmodel.Section, r viewmodel.Row, now time.Time) (fields []string, text string) {
	add := func(label, v string) {
		if v = clean(v); v != "" {
			fields = append(fields, label+v)
		}
	}
	if !s.ByRepo { // else its group says it
		add("", r.Repo)
	}
	switch s.Name {
	case viewmodel.SectionWaiting:
		add("stage ", string(r.Stage))
		add("waiting ", age(r.Since, now))
		return fields, clean(r.Ask)
	case viewmodel.SectionLanded:
		add("PR ", r.PR)
		if r.State == note.Dropped {
			text = clean("dropped: " + r.Summary)
		}
		return fields, text
	case viewmodel.SectionOpened:
		add("PR ", r.PR)
		return fields, ""
	case viewmodel.SectionMoving:
		add("", r.State.String())
		add("PR ", r.PR)
		return fields, clean(r.WaitsFor)
	}
	add("batch ", r.Batch)
	add("stage ", string(r.Stage))
	add("model ", model(r.Model, r.AboveMinimum))
	add("waiting ", age(r.Since, now))
	add("PR ", r.PR)
	for _, l := range r.Links {
		add("", l)
	}
	return fields, clean(r.Summary)
}

// model is a model's name, and that it ranks above what its record's tier needs.
func model(name string, above bool) string {
	if above {
		name += " (above the tier's minimum)"
	}
	return name
}

// age is how long ago since, a record's waiting_since, was; "" for none, or one that is no time.
func age(since string, now time.Time) string {
	at, err := time.ParseInLocation(record.SinceLayout, since, now.Location())
	if err != nil {
		return ""
	}
	switch d := max(now.Sub(at), 0); {
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%dh", int(d.Hours()))
	default:
		return fmt.Sprintf("%dd", int(d.Hours())/24)
	}
}

// pulseLines are the pulse, its verdict first.
func pulseLines(p viewmodel.Pulse) []string {
	most := "-"
	if p.Cap > 0 {
		most = fmt.Sprint(p.Cap)
	}
	out := []string{
		"Pulse: " + p.Verdict(),
		fmt.Sprintf("Pipeline: %d/%s agents running%s%d queued%s%d in review", p.Running, most, sep, p.Queue, sep, p.InReview),
		fmt.Sprintf("On you: %d waiting%s%d quick%s%d deep", p.OnYou, sep, p.Quick, sep, p.Deep),
	}
	if p.At.IsZero() {
		return append(out, "Budgets: not known, bosun has written no pulse")
	}
	at := " (" + p.At.UTC().Format(timeLayout) + ")"
	if len(p.Budgets) == 0 {
		return append(out, "Budgets: none configured"+at)
	}
	out = append(out, "Budgets"+at+":")
	for _, b := range p.Budgets {
		out = append(out, gutter+clean(budget(b)))
	}
	return out
}

func budget(b viewmodel.Budget) string {
	s := b.Account
	if b.Pool != "" {
		s += " (" + b.Pool + ")"
	}
	if b.Unknown != "" {
		return s + ": unknown, " + b.Unknown
	}
	if b.Over {
		s += ", ahead of pace"
	}
	var uses []string
	for _, w := range b.Windows {
		use := fmt.Sprintf("%s %.0f%% used", w.Name, w.Used*100)
		if !w.Reset.IsZero() {
			use += fmt.Sprintf(" of %.0f%% elapsed, resets %s", w.Elapsed*100, w.Reset.UTC().Format(timeLayout))
		}
		uses = append(uses, use)
	}
	if len(uses) == 0 {
		uses = []string{"no window used"}
	}
	s += ": " + strings.Join(uses, sep)
	if b.Failed != "" {
		s += " (kept reading; " + b.Failed + ")"
	}
	return s
}

// span is the first and last line of row n, its section's heading with the first row of one.
func (p page) span(n int) (first, last int) {
	is := func(l line) bool { return l.row == n }
	first = slices.IndexFunc(p.lines, is)
	last = first
	for last+1 < len(p.lines) && is(p.lines[last+1]) {
		last++
	}
	for first > 0 && p.lines[first-1].row < 0 && p.lines[first-1].text != "" {
		first--
	}
	return first, last
}
