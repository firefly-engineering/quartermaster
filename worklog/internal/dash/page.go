package dash

import (
	"fmt"
	"math"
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
	good
	chosen
	action
	caution
)

// styleSpan is a styled byte range [from, to) within a line's text.
type styleSpan struct {
	from, to int
	style    style
}

// line is one line of a screen, with nothing in it that a terminal would obey.
type line struct {
	text  string
	style style
	spans []styleSpan // non-overlapping, sorted by from, within [0, len(text)]
	row   int         // the index in page.rows of the row it is of, -1 for none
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

// shiftSpans returns spans shifted by delta bytes without mutating the caller's slice.
func shiftSpans(spans []styleSpan, delta int) []styleSpan {
	if delta == 0 || len(spans) == 0 {
		return spans
	}
	out := make([]styleSpan, len(spans))
	for i, sp := range spans {
		out[i] = styleSpan{from: sp.from + delta, to: sp.to + delta, style: sp.style}
	}
	return out
}

// sliceSpans returns the spans overlapping [from, to), clamped and shifted to start at 0.
func sliceSpans(spans []styleSpan, from, to int) []styleSpan {
	var out []styleSpan
	for _, sp := range spans {
		a, b := max(sp.from, from), min(sp.to, to)
		if a < b {
			out = append(out, styleSpan{from: a - from, to: b - from, style: sp.style})
		}
	}
	return out
}

// fitLine cuts l to width cells, clamping its spans to the text kept before any ellipsis.
func fitLine(l line, width int) line {
	if width <= 0 || ansi.StringWidth(l.text) <= width {
		return l
	}
	s := fit(l.text, width)
	if len(l.spans) > 0 {
		kept := strings.TrimSuffix(s, "…")
		l.spans = sliceSpans(l.spans, 0, len(kept))
	}
	l.text = s
	return l
}

// pageOf is m drawn for width cells, no limit when 0 or less.
func pageOf(m viewmodel.Model, now time.Time, width int) page {
	var p page
	add := func(st style, row int, s string) {
		p.lines = append(p.lines, line{text: fit(s, width), style: st, row: row})
	}
	for i, l := range pulseLines(m.Pulse, now, width) {
		add(l.style, l.row, l.text)
		if i == 0 { // below the verdict
			add(profileStyle(m.Profile), -1, "Profile: "+clean(m.Profile.String()))
			if !m.View.Moot() {
				add(viewStyle(m.View), -1, "View: "+clean(m.View.Pulse()))
			}
		}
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
			p.lines = append(p.lines, titleLine(r, n, width))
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

// profileStyle warns of what keeps bosun from doing what the developer may expect.
func profileStyle(p viewmodel.Profile) style {
	if p.Off() || p.Unread || p.Unknown != "" {
		return caution
	}
	return plain
}

// viewStyle warns of what the views do not show, or of a choice that is not followed.
func viewStyle(v viewmodel.View) style {
	if v.Unread || v.Unknown != "" || v.Hidden > 0 {
		return caution
	}
	return plain
}

// titleLine is a row's icon and title, then the actions it offers, which a long title makes room for.
func titleLine(r viewmodel.Row, row, width int) line {
	title := clean(r.Title)
	if title == "" {
		title = r.ID
	}
	head := gutter + string(r.State.Icon()) + " "
	acts, spans := actions(r)
	if acts == "" {
		return fitLine(line{text: head + title, style: plain, row: row}, width)
	}
	if room := width - ansi.StringWidth(head) - ansi.StringWidth(acts) - 2; width > 0 {
		title = fit(title, max(room, 1))
	}
	prefix := head + title + "  "
	return fitLine(line{
		text:  prefix + acts,
		style: plain,
		spans: shiftSpans(spans, len(prefix)),
		row:   row,
	}, width)
}

// actions formats the labels of what r offers and each label's byte span in the result, "" and nil
// for nothing.
func actions(r viewmodel.Row) (string, []styleSpan) {
	if len(r.Actions) == 0 {
		return "", nil
	}
	var b strings.Builder
	spans := make([]styleSpan, 0, len(r.Actions))
	for i, a := range r.Actions {
		if i > 0 {
			b.WriteByte(' ')
		}
		from := b.Len()
		b.WriteByte('[')
		b.WriteString(clean(a.Label))
		b.WriteByte(']')
		spans = append(spans, styleSpan{from: from, to: b.Len(), style: action})
	}
	return b.String(), spans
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
	if viewmodel.ShowsHeld(s.Name) {
		add("", held(r, now))
	}
	add("model ", model(r.Model, r.AboveMinimum))
	add("waiting ", age(r.Since, now))
	add("PR ", r.PR)
	for _, l := range r.Links {
		add("", l)
	}
	return fields, clean(r.Summary)
}

// held says that r's publish is held, since when and why; "" when it is not.
func held(r viewmodel.Row, now time.Time) string {
	if r.HeldSince == "" {
		return ""
	}
	s := "publish held"
	if a := age(r.HeldSince, now); a != "" {
		s += " " + a
	}
	return s + ": " + r.Held
}

// model is a model's name, and that it ranks above what its record's tier needs.
func model(name string, above bool) string {
	if above {
		name += " (above the tier's minimum)"
	}
	return name
}

// age is how long ago since, a record's waiting_since or held_since, was; "" for none, or one that is no time.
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

// Quota bar sizing and glyphs: block characters alone, eighths for the partial cell.
const (
	barMinWidth     = 12
	barMaxWidth     = 40
	barDefaultWidth = 20
	barShareDiv     = 4

	barFull  = '█'
	barEmpty = '░'
	barMark  = '│'

	winIndent = gutter + gutter
	colGap    = "  "
)

var barBlocks = [8]rune{barEmpty, '▏', '▎', '▍', '▌', '▋', '▊', '▉'}

// barWidth is the bar's cell width for a pane of width cells: a quarter of the pane clamped
// between barMinWidth and barMaxWidth, or barDefaultWidth when width has no limit.
func barWidth(paneWidth int) int {
	if paneWidth <= 0 {
		return barDefaultWidth
	}
	return min(max(paneWidth/barShareDiv, barMinWidth), barMaxWidth)
}

// quotaBar draws a bar of width cells filled to used (0..1) in eighths, with a pace mark at
// elapsed (0..1) when mark is true.
func quotaBar(used, elapsed float64, mark bool, width int) string {
	if width <= 0 {
		return ""
	}
	u := min(max(used, 0), 1)
	eighths := int(math.Round(u * float64(width*8)))
	full, rem := eighths/8, eighths%8

	cells := make([]rune, width)
	for i := range cells {
		switch {
		case i < full:
			cells[i] = barFull
		case i == full && rem > 0:
			cells[i] = barBlocks[rem]
		default:
			cells[i] = barEmpty
		}
	}
	if mark {
		e := min(max(elapsed, 0), 1)
		at := min(int(e*float64(width)), width-1)
		cells[at] = barMark
	}
	return string(cells)
}

// shortDuration formats d in at most two units ("4d 15h", "3h 25m", "12m", "<1m", "0m").
func shortDuration(d time.Duration) string {
	if d <= 0 {
		return "0m"
	}
	if d < time.Minute {
		return "<1m"
	}
	const day = 24 * time.Hour
	switch {
	case d >= day:
		days := int(d / day)
		hours := int((d % day) / time.Hour)
		if hours == 0 {
			return fmt.Sprintf("%dd", days)
		}
		return fmt.Sprintf("%dd %dh", days, hours)
	case d >= time.Hour:
		hours := int(d / time.Hour)
		mins := int((d % time.Hour) / time.Minute)
		if mins == 0 {
			return fmt.Sprintf("%dh", hours)
		}
		return fmt.Sprintf("%dh %dm", hours, mins)
	default:
		return fmt.Sprintf("%dm", int(d/time.Minute))
	}
}

// resetIn is the time left from now until reset, or "" when reset is zero.
func resetIn(reset, now time.Time) string {
	if reset.IsZero() {
		return ""
	}
	return shortDuration(reset.Sub(now))
}

// keptNote describes a kept reading's age, "" for a live reading.
func keptNote(b viewmodel.Budget, now time.Time) string {
	switch {
	case !b.Taken.IsZero():
		return "kept " + shortDuration(now.Sub(b.Taken)) + " old"
	case b.Failed != "":
		return "kept reading"
	default:
		return ""
	}
}

// wrapIndented cleans text and breaks it across lines prefixed with prefix so each fits within
// width cells; a width of 0 or less does not wrap.
func wrapIndented(prefix, text string, width int) []string {
	text = clean(text)
	if text == "" {
		return nil
	}
	inner := width - ansi.StringWidth(prefix)
	if width <= 0 || inner <= 0 {
		return []string{prefix + text}
	}
	var out []string
	for _, part := range strings.Split(wrap(text, inner), "\n") {
		out = append(out, prefix+strings.TrimRight(part, " "))
	}
	return out
}

// budgetStyle is the colour of b's lines, carrying only the pulse's verdict for that account.
func budgetStyle(b viewmodel.Budget) style {
	switch {
	case b.Unknown != "":
		return dim
	case b.Over:
		return alert
	default:
		return good
	}
}

// pulseLines are the pulse, its verdict first.
func pulseLines(p viewmodel.Pulse, now time.Time, width int) []line {
	most := "-"
	if p.Cap > 0 {
		most = fmt.Sprint(p.Cap)
	}
	out := []line{
		{text: "Pulse: " + p.Verdict(), style: heading, row: -1},
		{text: fmt.Sprintf("Pipeline: %d/%s agents running%s%d queued%s%d in review", p.Running, most, sep, p.Queue, sep, p.InReview), style: plain, row: -1},
		{text: fmt.Sprintf("On you: %d waiting%s%d quick%s%d deep", p.OnYou, sep, p.Quick, sep, p.Deep), style: plain, row: -1},
	}
	if p.At.IsZero() {
		return append(out, line{text: "Budgets: not known, bosun has written no pulse", style: plain, row: -1})
	}
	at := " (" + p.At.UTC().Format(timeLayout) + ")"
	if len(p.Budgets) == 0 {
		return append(out, line{text: "Budgets: none configured" + at, style: plain, row: -1})
	}
	out = append(out, line{text: "Budgets" + at + ":", style: plain, row: -1})
	return append(out, budgetLines(p.Budgets, now, width)...)
}

// budgetLines formats each account and its windows with columns aligned across all accounts.
func budgetLines(budgets []viewmodel.Budget, now time.Time, width int) []line {
	barW := barWidth(width)
	var nameW, resetW int
	for _, b := range budgets {
		if b.Unknown != "" {
			continue
		}
		for _, w := range b.Windows {
			nameW = max(nameW, ansi.StringWidth(clean(w.Name)))
			if !w.ResetPassed(now) {
				resetW = max(resetW, ansi.StringWidth(resetIn(w.Reset, now)))
			}
		}
	}
	var out []line
	for _, b := range budgets {
		st := budgetStyle(b)
		head := b.Account
		if b.Pool != "" {
			head += " (" + b.Pool + ")"
		}
		if b.Unknown != "" {
			out = append(out, line{text: gutter + clean(head+": unknown"), style: st, row: -1})
			for _, l := range wrapIndented(winIndent, b.Unknown, width) {
				out = append(out, line{text: l, style: st, row: -1})
			}
			continue
		}
		if b.Over {
			head += ", ahead of pace"
		}
		if len(b.Windows) == 0 {
			head += ": no window used"
		}
		if note := keptNote(b, now); note != "" {
			head += " (" + note + ")"
		}
		out = append(out, line{text: gutter + clean(head), style: st, row: -1})
		if b.Failed != "" {
			for _, l := range wrapIndented(winIndent, b.Failed, width) {
				out = append(out, line{text: l, style: st, row: -1})
			}
		}
		for _, w := range b.Windows {
			name := clean(w.Name)
			var sb strings.Builder
			sb.WriteString(winIndent)
			sb.WriteString(name)
			sb.WriteString(strings.Repeat(" ", nameW-ansi.StringWidth(name)))
			sb.WriteString(colGap)
			if w.ResetPassed(now) {
				sb.WriteString("reset since the reading")
				out = append(out, line{text: sb.String(), style: st, row: -1})
				continue
			}
			pct := fmt.Sprintf("%3.0f%%", min(max(w.Used, 0), 1)*100)
			bar := quotaBar(w.Used, w.Elapsed, !w.Reset.IsZero(), barW)
			reset := resetIn(w.Reset, now)

			sb.WriteString(bar)
			sb.WriteString(colGap)
			sb.WriteString(pct)
			if reset != "" {
				sb.WriteString(colGap)
				sb.WriteString(reset)
				if w.PastMark() {
					if pad := resetW - ansi.StringWidth(reset); pad > 0 {
						sb.WriteString(strings.Repeat(" ", pad))
					}
					sb.WriteString(colGap)
					sb.WriteString("past the mark")
				}
			}
			out = append(out, line{text: sb.String(), style: st, row: -1})
		}
	}
	return out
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
