package dashboard

import (
	"fmt"
	"html"
	"math"
	"slices"
	"strings"

	"github.com/firefly-engineering/quartermaster/worklog/internal/viewmodel"
)

// callouts maps a verdict to its Obsidian callout type, so each is coloured differently.
var callouts = map[string]string{viewmodel.VerdictAFK: "success", viewmodel.VerdictQuick: "warning", viewmodel.VerdictDesign: "danger"}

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

func windowDonut(account, label string, w viewmodel.Use) donut {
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

// Render is p as the pulse block's text, a callout of the verdict's type, between newlines.
func Render(p viewmodel.Pulse) string {
	v := p.Verdict()
	var b strings.Builder
	fmt.Fprintf(&b, "\n> [!%s] %s\n", callouts[v], v)
	cap := "-"
	if p.Cap > 0 {
		cap = fmt.Sprint(p.Cap)
	}
	fmt.Fprintf(&b, pipelinePrefix+"%d/%s agents running · %d queued · %d in review\n", p.Running, cap, p.Queue, p.InReview)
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

// profilePrefix and viewPrefix start the block's lines about the profile and the view filter, which go
// above pipelinePrefix's.
const (
	viewPrefix     = "> **View** "
	profilePrefix  = "> **Profile** "
	pipelinePrefix = "> **Pipeline** "
)

// ProfileLine is the pulse's line about p: the choice in force, then the others, each a link that makes
// it. link gives a choice's URI, "" when the vault can run none: the line then says where to choose.
func ProfileLine(p viewmodel.Profile, link func(choice string) string) string {
	inForce := p.InForce
	if p.Unknown != "" {
		inForce = ""
	}
	return choiceLine(profilePrefix+p.String(), profileKey, inForce, p.Choices, link)
}

// ViewLine is the pulse's line about the view filter v, as ProfileLine is about the profile, "" when v
// is moot.
func ViewLine(v viewmodel.View, link func(choice string) string) string {
	if v.Moot() {
		return ""
	}
	inForce := v.InForce
	if v.Unknown != "" || v.Unread {
		inForce = ""
	}
	return choiceLine(viewPrefix+v.Pulse(), viewKey, inForce, v.Choices, link)
}

// choiceLine is line and, of choices, those that are not inForce, to be made by link or in the property
// key.
func choiceLine(line, key, inForce string, choices []string, link func(choice string) string) string {
	var links, names []string
	for _, c := range choices {
		if c == inForce {
			continue
		}
		names = append(names, "`"+c+"`")
		if uri := link(c); uri != "" {
			links = append(links, "["+c+"]("+uri+")")
		}
	}
	if len(links) == len(names) {
		return line + " · switch to " + strings.Join(links, " · ")
	}
	return line + " · set `" + key + "` in [[" + strings.TrimSuffix(ProjectsFile, ".md") + "]] to " + strings.Join(names, ", ")
}

// WithProfile is block, a pulse's text, with line, a ProfileLine, in place of the one it has, or above
// the pipeline when it has none. A block with neither is returned as it is.
func WithProfile(block, line string) string { return withLine(block, profilePrefix, line) }

// WithView is block with line, a ViewLine, as WithProfile is with a ProfileLine; an empty line takes
// the one it has out.
func WithView(block, line string) string { return withLine(block, viewPrefix, line) }

func withLine(block, prefix, line string) string {
	lines := strings.Split(block, "\n")
	starts := func(prefix string) int {
		return slices.IndexFunc(lines, func(l string) bool { return strings.HasPrefix(l, prefix) })
	}
	if i := starts(prefix); i >= 0 && line == "" {
		lines = slices.Delete(lines, i, i+1)
	} else if i >= 0 {
		lines[i] = line
	} else if i := starts(pipelinePrefix); i >= 0 && line != "" {
		lines = slices.Insert(lines, i, line)
	}
	return strings.Join(lines, "\n")
}

// PageWithProfile is WithProfile of the pulse of page, and whether that changed it.
func PageWithProfile(page []byte, line string) ([]byte, bool) {
	return WithPulse(page, WithProfile(pulseBody(page), line))
}

// PageWithView is WithView of the pulse of page, and whether that changed it.
func PageWithView(page []byte, line string) ([]byte, bool) {
	return WithPulse(page, WithView(pulseBody(page), line))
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
