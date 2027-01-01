package dash

import (
	"cmp"
	"fmt"
	"strings"
	"time"

	"github.com/charmbracelet/x/ansi"

	"github.com/firefly-engineering/quartermaster/internal/tracker"
	"github.com/firefly-engineering/quartermaster/worklog/internal/publish"
	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
	"github.com/firefly-engineering/quartermaster/worklog/internal/runlog"
	"github.com/firefly-engineering/quartermaster/worklog/internal/viewmodel"
)

// detailOf is the record r, its row and the diff of what refused it, nil for none, drawn for width cells, no limit when 0 or less. Nothing is
// cut: what is longer than a line goes on in the next.
func detailOf(r *record.Record, row viewmodel.Row, d *diff, now time.Time, width int) []line {
	var out []line
	add := func(st style, s string) {
		out = append(out, wrapLine(line{text: s, style: st, row: -1}, width)...)
	}
	section := func(name string) {
		add(plain, "")
		add(heading, "== "+name+" ==")
	}

	add(heading, cmp.Or(clean(r.Title), r.ID))
	field := func(key, v string) {
		if v = clean(v); v != "" {
			add(plain, key+": "+v)
		}
	}
	list := func(key string, vs []string) { field(key, strings.Join(vs, ", ")) }
	if acts, spans := actions(row); acts != "" {
		const prefix = "offers: "
		out = append(out, wrapLine(line{
			text:  prefix + acts,
			style: plain,
			spans: shiftSpans(spans, len(prefix)),
			row:   -1,
		}, width)...)
	}
	field("id", r.ID)
	field(record.KeyState, r.State.String())
	field("waits on you", string(row.Why))
	field("since", r.WaitingSince)
	field("waiting", age(r.WaitingSince, now))
	field(record.KeyKind, string(r.Kind))
	field(record.KeyRepo, r.Repo)
	if r.Ref != (tracker.Ref{}) {
		field(record.KeyRef, r.Ref.String())
	}
	field(record.KeyBatch, r.Batch)
	field(record.KeyTier, r.Tier)
	field(record.KeyRoute, r.Route)
	list(record.KeyLabels, r.Labels)
	if r.Next > 0 {
		field(record.KeyNext, fmt.Sprint(r.Next))
	}
	if !r.ToReview() { // what it waits for says it, in other words than the publisher's
		field(record.KeyPhase, string(r.Phase))
	}
	field(record.KeyStage, string(r.Stage))
	field(record.KeyGate, r.Gate)
	field("held", held(row, now))
	field(record.KeyHeldSince, row.HeldSince)
	field("reviewer stopped", r.ReviewerStopped)
	field(record.KeyModel, model(r.Model, row.AboveMinimum))
	field(record.KeyHarness, r.Harness)
	field(record.KeyHarnessVersion, r.HarnessVersion)
	field(record.KeyPR, r.PR)
	for _, l := range r.Links {
		field("link", l)
	}
	list(record.KeyBranch, r.Branches)
	list(record.KeyForced, r.Forced)
	field(record.KeyPane, r.Pane)
	field(record.KeyPaneMachine, row.PaneMachine)
	if r.Blocked {
		field(record.KeyBlocked, viewmodel.AskBlocked)
	}
	field(record.KeyWS, r.WS)
	field(record.KeyMachine, row.Machine)
	field(record.KeyCreated, r.Created)
	field(record.KeyChanged, r.Changed)
	field(record.KeyClosed, r.Closed)
	if rw := r.Rework; rw != nil {
		field(record.KeyRework, strings.TrimSpace(cmp.Or(rw.Outcome, "at work")+" "+rw.Reason))
	}
	for _, d := range r.Decisions {
		field("decision", d.Name+" "+cmp.Or(d.Answer, "no answer: "+d.Reason))
	}
	if r.Done {
		field(record.KeyDone, "true")
	}
	for _, f := range r.Followups {
		field("follow-up", f.Title+" "+f.URL)
	}

	if row.Question != "" {
		section("It asks")
		add(plain, clean(row.Question))
	}
	if d != nil {
		section("What it changed there")
		switch {
		case !d.read:
			add(dim, "being read")
		case d.err != nil:
			add(alert, "! the diff cannot be shown: "+clean(d.err.Error()))
		}
		for _, l := range d.lines {
			add(plain, l)
		}
	}
	if r.Summary != "" {
		section("Summary")
		add(plain, clean(r.Summary))
	}

	if rv := r.DevReview; rv != nil {
		section(fmt.Sprintf("Comments of your last review: %d", len(rv.Comments)))
		for i, c := range rv.Comments {
			add(plain, fmt.Sprintf("%d. %s", i+1, clean(c.String())))
		}
	}

	var open, settled []runlog.ReviewItem
	for _, i := range r.Recommendations {
		if i.OpenBlocking(r.ReviewRound) {
			open = append(open, i)
		} else {
			settled = append(settled, i)
		}
	}
	items := func(name string, is []runlog.ReviewItem) {
		if len(is) == 0 {
			return
		}
		section(fmt.Sprintf("%s: %d", name, len(is)))
		for _, i := range is {
			s := fmt.Sprintf("- %s, round %d: %s", i.Class, i.Round, i.Recommendation)
			if i.Answer != "" {
				s += " [" + strings.TrimSpace(string(i.Answer)+" "+i.Reason) + "]"
			}
			add(plain, clean(s))
		}
	}
	items("Open blocking recommendations", open)
	items("Other recommendations", settled)
	if r.AdviceNotKept > 0 {
		add(dim, fmt.Sprintf("%d more advised by the last review, not kept", r.AdviceNotKept))
	}
	items("Recommendations of earlier runs", r.Earlier)

	if body := strings.TrimSpace(r.Body); body != "" {
		section("Body")
		for l := range strings.Lines(body) {
			l = strings.ReplaceAll(strings.TrimRight(l, "\r\n"), "\t", "    ")
			add(plain, publish.Printable(l))
		}
	}
	return out
}

// wrap is s with a line break wherever it would pass width cells, no limit when 0 or less.
func wrap(s string, width int) string {
	if width <= 0 {
		return s
	}
	return ansi.Wrap(s, width, "")
}

// wrapLine wraps l to width cells, carrying its spans across every line break.
func wrapLine(l line, width int) []line {
	wrapped := strings.Split(wrap(l.text, width), "\n")
	out := make([]line, 0, len(wrapped))
	pos := 0
	for _, s := range wrapped {
		if s == "" {
			out = append(out, line{text: "", style: l.style, row: l.row})
			continue
		}
		for pos < len(l.text) && l.text[pos] == ' ' && !strings.HasPrefix(l.text[pos:], s) {
			pos++
		}
		var spans []styleSpan
		if strings.HasPrefix(l.text[pos:], s) {
			spans = sliceSpans(l.spans, pos, pos+len(s))
			pos += len(s)
		}
		out = append(out, line{text: s, style: l.style, spans: spans, row: l.row})
	}
	return out
}
