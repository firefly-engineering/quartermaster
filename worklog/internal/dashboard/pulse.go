package dashboard

import (
	"fmt"
	"html"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
)

// The verdicts of the pulse: what the developer should do now (ADR 0022).
const (
	VerdictAFK    = "AFK ok"
	VerdictQuick  = "quick unblock"
	VerdictDesign = "design session"
)

// callouts maps a verdict to its Obsidian callout type, so each is coloured differently.
var callouts = map[string]string{VerdictAFK: "success", VerdictQuick: "warning", VerdictDesign: "danger"}

// Counts is what the records say of the pipeline and of what waits on the developer.
type Counts struct {
	Running  int // agents running: IN_PROGRESS records with a fresh checkout whose phase runs an agent (vocab.AgentRunning)
	Queue    int // the agent queue's depth: TODO issues with a route
	InReview int // records IN_REVIEW
	Quick    int // records waiting on the developer that are not Deep, a PR in review included
	Deep     int // records waiting on the developer that are Deep
	OnYou    int // the rows of *Waiting on you*, which Quick and Deep count too where they ask
}

// Waiting is the Go twin of the filter *Quick feedback* and *Design session* share: an open
// record that asks something of the developer, by its phase while WAITING or by its kind.
func Waiting(r *record.Record) bool {
	if r.State == note.Done || r.State == note.Dropped {
		return false
	}
	if r.State == note.Waiting && r.Asks() {
		return true
	}
	return slices.Contains(waitingKinds, r.Kind)
}

// Count reads rs once.
func Count(rs []*record.Record) Counts {
	var c Counts
	for _, r := range rs {
		switch {
		case r.AgentRunning():
			c.Running++
		case (r.Kind == record.KindIssue || r.Kind == record.KindBatch) && r.State == note.Todo && r.Route != "":
			c.Queue++
		case r.State == note.InReview:
			c.InReview++
		}
		if r.WaitsOnDeveloper() {
			c.OnYou++
		}
		if r.State == note.InReview {
			c.Quick++ // a PR waiting on review is the developer's to look at
		} else if Waiting(r) {
			if Deep(r.Tier, r.Phase) {
				c.Deep++
			} else {
				c.Quick++
			}
		}
	}
	return c
}

// Verdict is `design session` when anything is deep, else `quick unblock` when anything is in
// *Waiting on you* or quick
// or the pipeline is empty with its queue blocked (nothing runs though work is queued: the
// pulse is written after the passes, so a queue they could start is not left), else `AFK ok`.
func (c Counts) Verdict() string {
	switch {
	case c.Deep > 0:
		return VerdictDesign
	case c.OnYou > 0, c.Quick > 0, c.Running == 0 && c.Queue > 0:
		return VerdictQuick
	}
	return VerdictAFK
}

// Use is one window of an account's budget.
type Use struct {
	Name    string
	Used    float64   // 0 to 1
	Elapsed float64   // 0 to 1
	Reset   time.Time // zero when unknown
}

// Budget is one account's budget.
type Budget struct {
	Account string
	Pool    string
	Unknown string // why its usage is unreadable; "" when read
	Over    bool   // ahead of pace
	Failed  string // why Windows are of a kept reading; "" when just read
	Windows []Use
}

// Pulse is everything the block says.
type Pulse struct {
	Counts
	Cap     int // [dispatch] max; 0 when none is set
	Budgets []Budget
	At      time.Time
}

// updatedPrefix starts the block's last line, the one a rewrite leaves alone when nothing else
// changed.
const updatedPrefix = "> Updated "

// percentStep rounds the percentages shown, so a window's elapsed time does not change the
// block, and commit the vault, on every tick.
const percentStep = 5

func pct(f float64) int {
	return min(max(int(math.Round(f*100/percentStep))*percentStep, 0), 100)
}

// Donut geometry and colours: a 38x48 viewBox rendered at 2x (76x96) with r=15.915 so the ring's
// circumference is 100 and stroke-dasharray values are percentages.
const (
	donutCX        = 19
	donutCY        = 19
	donutR         = 15.915
	donutWidth     = 3.5
	tickInnerR     = 13.0
	tickOuterR     = 18.5
	donutTrack     = "#8884"
	donutGreen     = "#3fb950"
	donutAmber     = "#d29922"
	donutRed       = "#f85149"
	donutAmberBand = 20 // percentage points ahead of elapsed before turning red
)

type donut struct {
	title, center, caption string
	arc                    bool
	used                   int
	colour                 string
	tick                   bool
	elapsed                int
}

func donutColour(used, elapsed int) string {
	switch {
	case used <= elapsed:
		return donutGreen
	case used-elapsed <= donutAmberBand:
		return donutAmber
	}
	return donutRed
}

func escapeSVG(s string) string {
	return html.EscapeString(strings.Join(strings.Fields(s), " "))
}

func writeDonut(b *strings.Builder, d donut) {
	fmt.Fprintf(b, `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 38 48" width="76" height="96">`+
		`<title>%s</title>`+
		`<circle cx="%d" cy="%d" r="%.3f" fill="none" stroke="%s" stroke-width="%.1f"/>`,
		escapeSVG(d.title), donutCX, donutCY, donutR, donutTrack, donutWidth)
	if d.arc {
		fmt.Fprintf(b, `<circle cx="%d" cy="%d" r="%.3f" fill="none" stroke="%s" stroke-width="%.1f" stroke-dasharray="%d %d" stroke-dashoffset="25"/>`,
			donutCX, donutCY, donutR, d.colour, donutWidth, d.used, 100-d.used)
	}
	if d.tick {
		angle := 2*math.Pi*float64(d.elapsed)/100 - math.Pi/2
		cos, sin := math.Cos(angle), math.Sin(angle)
		fmt.Fprintf(b, `<line x1="%.2f" y1="%.2f" x2="%.2f" y2="%.2f" stroke="currentColor" stroke-width="1.2"/>`,
			donutCX+tickInnerR*cos, donutCY+tickInnerR*sin,
			donutCX+tickOuterR*cos, donutCY+tickOuterR*sin)
	}
	fmt.Fprintf(b, `<text x="%d" y="%d" text-anchor="middle" dominant-baseline="central" font-size="9" font-weight="600" fill="currentColor">%s</text>`+
		`<text x="%d" y="44" text-anchor="middle" font-size="5" fill="currentColor">%s</text></svg>`,
		donutCX, donutCY, escapeSVG(d.center), donutCX, escapeSVG(d.caption))
}

func windowDonut(account, label string, w Use) donut {
	used, elapsed := pct(w.Used), pct(w.Elapsed)
	d := donut{
		title:   fmt.Sprintf("%s %s: %d%% used", label, w.Name, used),
		center:  fmt.Sprintf("%d%%", used),
		caption: account + " " + w.Name,
		arc:     true,
		used:    used,
		colour:  donutGreen,
	}
	if !w.Reset.IsZero() {
		d.title += fmt.Sprintf(" of %d%% elapsed, resets %s", elapsed, w.Reset.UTC().Format("2006-01-02 15:04 UTC"))
		d.colour = donutColour(used, elapsed)
		d.tick = true
		d.elapsed = elapsed
	}
	return d
}

// Render is the pulse block's text, a callout of the verdict's type, between newlines.
func (p Pulse) Render() string {
	v := p.Verdict()
	var b strings.Builder
	fmt.Fprintf(&b, "\n> [!%s] %s\n", callouts[v], v)
	cap := "-"
	if p.Cap > 0 {
		cap = fmt.Sprint(p.Cap)
	}
	fmt.Fprintf(&b, "> **Pipeline** %d/%s agents running · %d queued · %d in review\n", p.Running, cap, p.Queue, p.InReview)
	fmt.Fprintf(&b, "> **On you** %d waiting · %d quick · %d deep\n", p.OnYou, p.Quick, p.Deep)
	b.WriteString("> **Budgets**")
	if len(p.Budgets) == 0 {
		b.WriteString(" none configured\n")
	} else {
		b.WriteString("\n> ")
		for _, a := range p.Budgets {
			label := a.Account
			if a.Pool != "" {
				label += " (" + a.Pool + ")"
			}
			switch {
			case a.Unknown != "":
				writeDonut(&b, donut{title: fmt.Sprintf("%s: unknown (%s)", label, a.Unknown), center: "?", caption: a.Account})
			case len(a.Windows) == 0:
				writeDonut(&b, donut{title: label + ": no window used", center: "0%", caption: a.Account})
			default:
				for _, w := range a.Windows {
					d := windowDonut(a.Account, label, w)
					if a.Failed != "" {
						d.title += " (kept reading; " + a.Failed + ")"
					}
					writeDonut(&b, d)
				}
			}
		}
		b.WriteString("\n")
	}
	fmt.Fprintf(&b, "%s%s\n", updatedPrefix, p.At.UTC().Format("2006-01-02 15:04 UTC"))
	return b.String()
}

// HasPulse reports whether page has the pulse's markers, in order.
func HasPulse(page []byte) bool {
	s := string(page)
	i := strings.Index(s, PulseStart)
	return i >= 0 && strings.Contains(s[i+len(PulseStart):], PulseEnd)
}

// WithPulse is the page cur with the text between its markers replaced by block, and whether
// that changed it. A block that differs from the one there only in its updated time is no
// change, so the page, and the vault's history, move only when the pulse does. A page with no
// markers is the developer's: it is returned as it is, unchanged.
func WithPulse(cur []byte, block string) ([]byte, bool) {
	s := string(cur)
	i := strings.Index(s, PulseStart)
	if i < 0 {
		return cur, false
	}
	i += len(PulseStart)
	j := strings.Index(s[i:], PulseEnd)
	if j < 0 {
		return cur, false
	}
	j += i
	if stripUpdated(s[i:j]) == stripUpdated(block) {
		return cur, false
	}
	return []byte(s[:i] + block + s[j:]), true
}

// stripUpdated is block without its last line when that says when it was updated.
func stripUpdated(block string) string {
	trimmed := strings.TrimRight(block, "\n")
	k := strings.LastIndex(trimmed, "\n")
	if k >= 0 && strings.HasPrefix(trimmed[k+1:], updatedPrefix) {
		return trimmed[:k]
	}
	return trimmed
}
