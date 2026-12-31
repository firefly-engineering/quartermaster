package dashboard

import (
	"encoding/xml"
	"math"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/firefly-engineering/quartermaster/worklog/internal/viewmodel"
)

var at = time.Date(2026, 12, 20, 9, 30, 0, 0, time.UTC)

type svgDoc struct {
	ViewBox string      `xml:"viewBox,attr"`
	Width   string      `xml:"width,attr"`
	Height  string      `xml:"height,attr"`
	Title   string      `xml:"title"`
	Circles []svgCircle `xml:"circle"`
	Lines   []svgLine   `xml:"line"`
	Texts   []svgText   `xml:"text"`
}

type svgCircle struct {
	CX         string `xml:"cx,attr"`
	CY         string `xml:"cy,attr"`
	R          string `xml:"r,attr"`
	Stroke     string `xml:"stroke,attr"`
	DashArray  string `xml:"stroke-dasharray,attr"`
	DashOffset string `xml:"stroke-dashoffset,attr"`
}

type svgLine struct {
	X1     string `xml:"x1,attr"`
	Y1     string `xml:"y1,attr"`
	X2     string `xml:"x2,attr"`
	Y2     string `xml:"y2,attr"`
	Stroke string `xml:"stroke,attr"`
}

type svgText struct {
	Body string `xml:",chardata"`
}

// parseDonuts extracts the single Budgets donut row from a rendered pulse block and parses every
// inline <svg> element as XML.
func parseDonuts(t *testing.T, rendered string) (row string, docs []svgDoc) {
	t.Helper()
	lines := strings.Split(strings.Trim(rendered, "\n"), "\n")
	idx := -1
	for i, l := range lines {
		if l == "> **Budgets**" {
			idx = i + 1
			break
		}
	}
	if idx < 0 || idx >= len(lines) {
		t.Fatalf("no Budgets donut row in:\n%s", rendered)
	}
	row = lines[idx]
	if !strings.HasPrefix(row, "> <svg") {
		t.Fatalf("budgets row does not start with inline SVG: %q", row)
	}
	// The next line must be the Updated line: every donut stays on one callout line.
	if idx+1 >= len(lines) || !strings.HasPrefix(lines[idx+1], updatedPrefix) {
		t.Fatalf("budgets spanned more than one line:\n%s", rendered)
	}
	raw := strings.TrimPrefix(row, "> ")
	var wrap struct {
		SVGs []svgDoc `xml:"svg"`
	}
	if err := xml.Unmarshal([]byte("<row>"+raw+"</row>"), &wrap); err != nil {
		t.Fatalf("budgets row is not valid XML (%v):\n%s", err, raw)
	}
	return row, wrap.SVGs
}

func TestRenderSaysEverythingInACalloutOfTheVerdict(t *testing.T) {
	t.Parallel()
	p := viewmodel.Pulse{
		Counts: viewmodel.Counts{Running: 2, Queue: 3, InReview: 1, Quick: 2, Deep: 0}, Cap: 4, At: at,
		Budgets: []viewmodel.Budget{
			{Account: "work", Windows: []viewmodel.Use{
				{Name: "5h", Used: 0.41, Elapsed: 0.62, Reset: time.Date(2026, 12, 20, 14, 0, 0, 0, time.UTC)},
				{Name: "weekly", Used: 0.1, Elapsed: 0.3, Reset: time.Date(2026, 12, 24, 0, 0, 0, 0, time.UTC)}}},
			{Account: "gem", Pool: "Gemini Models", Over: true, Windows: []viewmodel.Use{{Name: "5h", Used: 0.9, Elapsed: 0.2, Reset: at.Add(time.Hour)}}},
			{Account: "home", Unknown: "no reading kept:\npipe it"},
		},
	}
	got := Render(p)
	lines := strings.Split(strings.Trim(got, "\n"), "\n")
	wantHead := []string{
		"> [!warning] quick unblock",
		"> **Pipeline** 2/4 agents running · 3 queued · 1 in review",
		"> **On you** 0 waiting · 2 quick · 0 deep",
		"> **Budgets**",
	}
	if len(lines) != 6 {
		t.Fatalf("got %d callout lines, want 6:\n%s", len(lines), got)
	}
	for i, w := range wantHead {
		if lines[i] != w {
			t.Errorf("line %d = %q, want %q", i, lines[i], w)
		}
	}
	if lines[5] != "> Updated 2026-12-20 09:30 UTC" {
		t.Errorf("updated line = %q", lines[5])
	}

	_, svgs := parseDonuts(t, got)
	if len(svgs) != 4 {
		t.Fatalf("got %d donuts, want 4", len(svgs))
	}
	wantTitles := []string{
		"work 5h: 40% used of 60% elapsed, resets 2026-12-20 14:00 UTC",
		"work weekly: 10% used of 30% elapsed, resets 2026-12-24 00:00 UTC",
		"gem (Gemini Models) 5h: 90% used of 20% elapsed, resets 2026-12-20 10:30 UTC",
		"home: unknown (no reading kept: pipe it)",
	}
	wantCaptions := []string{"work 5h", "work weekly", "gem 5h", "home"}
	for i, d := range svgs {
		if d.ViewBox != "0 0 38 48" || d.Width != "76" || d.Height != "96" {
			t.Errorf("donut %d box = (%q, %q, %q)", i, d.ViewBox, d.Width, d.Height)
		}
		if d.Title != wantTitles[i] {
			t.Errorf("donut %d title = %q, want %q", i, d.Title, wantTitles[i])
		}
		if len(d.Texts) != 2 || d.Texts[1].Body != wantCaptions[i] {
			t.Errorf("donut %d texts = %+v, want caption %q", i, d.Texts, wantCaptions[i])
		}
	}

	for v, typ := range map[string]string{viewmodel.VerdictAFK: "success", viewmodel.VerdictQuick: "warning", viewmodel.VerdictDesign: "danger"} {
		if callouts[v] != typ {
			t.Errorf("callout of %q = %q", v, callouts[v])
		}
	}
	if got := Render(viewmodel.Pulse{At: at}); !strings.Contains(got, "[!success] AFK ok") || !strings.Contains(got, "0/- agents") || !strings.Contains(got, "> **Budgets** none configured\n") {
		t.Errorf("empty render:\n%s", got)
	}
}

func mustFloat(t *testing.T, s string) float64 {
	t.Helper()
	f, err := strconv.ParseFloat(s, 64)
	if err != nil {
		t.Fatalf("parse float %q: %v", s, err)
	}
	return f
}

func TestRenderDonutGeometry(t *testing.T) {
	t.Parallel()
	reset := time.Date(2026, 12, 20, 21, 10, 0, 0, time.UTC)
	tests := []struct {
		name      string
		used      float64
		elapsed   float64
		wantDash  string
		wantLabel string
		wantAngle float64 // radians from +x axis (clockwise on screen): -pi/2 top, 0 right, pi/2 bottom
	}{
		{"0% used, 50% elapsed", 0, 0.5, "0 100", "0%", math.Pi / 2},
		{"25% used, 25% elapsed", 0.25, 0.25, "25 75", "25%", 0},
		{"50% used, 100% elapsed", 0.5, 1, "50 50", "50%", -math.Pi / 2},
		{"100% used, 0% elapsed", 1, 0, "100 0", "100%", -math.Pi / 2},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := Render(viewmodel.Pulse{At: at, Budgets: []viewmodel.Budget{{Account: "claude", Windows: []viewmodel.Use{
				{Name: "5h", Used: tt.used, Elapsed: tt.elapsed, Reset: reset},
			}}}})
			_, svgs := parseDonuts(t, got)
			if len(svgs) != 1 {
				t.Fatalf("got %d donuts, want 1", len(svgs))
			}
			d := svgs[0]
			if len(d.Circles) != 2 {
				t.Fatalf("got %d circles, want 2 (track + used arc)", len(d.Circles))
			}
			track, arc := d.Circles[0], d.Circles[1]
			if track.R != "15.915" || track.Stroke != "#8884" {
				t.Errorf("track = %+v", track)
			}
			if arc.R != "15.915" || arc.DashArray != tt.wantDash || arc.DashOffset != "25" {
				t.Errorf("arc = %+v, want dash %q offset 25", arc, tt.wantDash)
			}
			if len(d.Lines) != 1 || d.Lines[0].Stroke != "currentColor" {
				t.Fatalf("tick = %+v, want 1 currentColor line", d.Lines)
			}
			// Verify the tick sits on the ray at wantAngle and crosses the ring (r = 15.915) around (19, 19).
			const cx, cy, ringR = 19.0, 19.0, 15.915
			x1, y1 := mustFloat(t, d.Lines[0].X1), mustFloat(t, d.Lines[0].Y1)
			x2, y2 := mustFloat(t, d.Lines[0].X2), mustFloat(t, d.Lines[0].Y2)
			r1 := math.Hypot(x1-cx, y1-cy)
			r2 := math.Hypot(x2-cx, y2-cy)
			if !(min(r1, r2) < ringR && max(r1, r2) > ringR) {
				t.Errorf("tick radii (%.2f, %.2f) do not cross ring r=%.3f", r1, r2, ringR)
			}
			dx, dy := math.Cos(tt.wantAngle), math.Sin(tt.wantAngle)
			for _, pt := range [][3]float64{{x1, y1, r1}, {x2, y2, r2}} {
				if math.Abs(pt[0]-(cx+pt[2]*dx)) > 0.15 || math.Abs(pt[1]-(cy+pt[2]*dy)) > 0.15 {
					t.Errorf("tick point (%.2f, %.2f) off ray %.2f rad (expected %.2f, %.2f)",
						pt[0], pt[1], tt.wantAngle, cx+pt[2]*dx, cy+pt[2]*dy)
				}
			}
			if len(d.Texts) != 2 || d.Texts[0].Body != tt.wantLabel || d.Texts[1].Body != "claude 5h" {
				t.Errorf("texts = %+v, want %q and %q", d.Texts, tt.wantLabel, "claude 5h")
			}
		})
	}
}

func TestRenderDonutColours(t *testing.T) {
	t.Parallel()
	reset := at.Add(time.Hour)
	tests := []struct {
		name    string
		used    float64
		elapsed float64
		want    string
	}{
		{"below elapsed is green", 0.20, 0.50, "#3fb950"},
		{"equal to elapsed is green", 0.50, 0.50, "#3fb950"},
		{"ahead by 5 points is amber", 0.55, 0.50, "#d29922"},
		{"ahead by 20 points is amber", 0.70, 0.50, "#d29922"},
		{"ahead by 25 points is red", 0.75, 0.50, "#f85149"},
		{"full at 0% elapsed is red", 1.00, 0.00, "#f85149"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := Render(viewmodel.Pulse{At: at, Budgets: []viewmodel.Budget{{Account: "claude", Windows: []viewmodel.Use{
				{Name: "5h", Used: tt.used, Elapsed: tt.elapsed, Reset: reset},
			}}}})
			_, svgs := parseDonuts(t, got)
			if len(svgs) != 1 || len(svgs[0].Circles) != 2 {
				t.Fatalf("unexpected donut: %+v", svgs)
			}
			if stroke := svgs[0].Circles[1].Stroke; stroke != tt.want {
				t.Errorf("arc stroke = %q, want %q", stroke, tt.want)
			}
		})
	}
}

func TestRenderUnknownAccountDonut(t *testing.T) {
	t.Parallel()
	got := Render(viewmodel.Pulse{At: at, Budgets: []viewmodel.Budget{
		{Account: "home", Unknown: "no reading kept"},
		{Account: "idle"},
		{Account: "fresh", Windows: []viewmodel.Use{{Name: "5h", Used: 0.3}}},
	}})
	_, svgs := parseDonuts(t, got)
	if len(svgs) != 3 {
		t.Fatalf("got %d donuts, want 3", len(svgs))
	}
	d := svgs[0]
	if len(d.Circles) != 1 || d.Circles[0].Stroke != "#8884" || d.Circles[0].R != "15.915" {
		t.Errorf("unknown account circles = %+v, want single grey track ring", d.Circles)
	}
	if len(d.Lines) != 0 {
		t.Errorf("unknown account should have no elapsed tick: %+v", d.Lines)
	}
	if len(d.Texts) != 2 || d.Texts[0].Body != "?" || d.Texts[1].Body != "home" {
		t.Errorf("unknown account texts = %+v, want ? and home", d.Texts)
	}
	if !strings.Contains(d.Title, "home") || !strings.Contains(d.Title, "no reading kept") {
		t.Errorf("unknown account title = %q", d.Title)
	}
	if idle := svgs[1]; len(idle.Circles) != 1 || len(idle.Lines) != 0 || idle.Texts[0].Body != "0%" || idle.Texts[1].Body != "idle" || idle.Title != "idle: no window used" {
		t.Errorf("no-window account donut = %+v", idle)
	}
	if fresh := svgs[2]; fresh.Title != "fresh 5h: 30% used" || len(fresh.Lines) != 0 || len(fresh.Circles) != 2 || fresh.Circles[1].Stroke != "#3fb950" {
		t.Errorf("zero-reset window donut = %+v", fresh)
	}
}

func TestRenderKeptReadingSaysWhy(t *testing.T) {
	t.Parallel()
	got := Render(viewmodel.Pulse{At: at, Budgets: []viewmodel.Budget{
		{Account: "claude", Failed: "HTTP 401", Windows: []viewmodel.Use{{Name: "5h", Used: 0.3}}},
	}})
	_, svgs := parseDonuts(t, got)
	if len(svgs) != 1 || svgs[0].Title != "claude 5h: 30% used (kept reading; HTTP 401)" {
		t.Errorf("donuts = %+v", svgs)
	}
}

func TestRenderEscapesSVGText(t *testing.T) {
	t.Parallel()
	got := Render(viewmodel.Pulse{At: at, Budgets: []viewmodel.Budget{
		{Account: `a<b&"c"`, Pool: `p>q's`, Windows: []viewmodel.Use{
			{Name: `5h<x>`, Used: 0.2, Elapsed: 0.5, Reset: at.Add(time.Hour)},
		}},
		{Account: `<bad>&1`, Unknown: "err <boom>\n& more"},
	}})
	row, svgs := parseDonuts(t, got)
	if strings.Contains(row, "<bad>") || strings.Contains(row, "<boom>") || strings.Contains(row, "<x>") {
		t.Errorf("unescaped angle brackets in SVG row:\n%s", row)
	}
	if len(svgs) != 2 {
		t.Fatalf("got %d donuts, want 2", len(svgs))
	}
	if svgs[0].Texts[1].Body != `a<b&"c" 5h<x>` {
		t.Errorf("escaped window caption decoded = %q", svgs[0].Texts[1].Body)
	}
	if !strings.Contains(svgs[0].Title, `a<b&"c" (p>q's) 5h<x>: 20% used of 50% elapsed`) {
		t.Errorf("escaped window title decoded = %q", svgs[0].Title)
	}
	if svgs[1].Texts[1].Body != `<bad>&1` {
		t.Errorf("escaped unknown caption decoded = %q", svgs[1].Texts[1].Body)
	}
	if svgs[1].Title != `<bad>&1: unknown (err <boom> & more)` {
		t.Errorf("escaped unknown title decoded = %q", svgs[1].Title)
	}
}

func TestWithPulseWritesOnlyBetweenTheMarkers(t *testing.T) {
	t.Parallel()
	page := Page()
	block := Render(viewmodel.Pulse{At: at})
	got, changed := WithPulse(page, block)
	if !changed {
		t.Fatal("the empty block was not replaced")
	}
	if !strings.HasPrefix(string(got), string(page[:strings.Index(string(page), PulseStart)+len(PulseStart)])) ||
		!strings.Contains(string(got), block+PulseEnd) || !strings.HasSuffix(string(got), string(page[strings.Index(string(page), PulseEnd):])) {
		t.Errorf("the page changed outside the block:\n%s", got)
	}
	// The same pulse a minute later is no change; a different one is.
	later := Render(viewmodel.Pulse{At: at.Add(time.Minute)})
	if again, changed := WithPulse(got, later); changed || string(again) != string(got) {
		t.Errorf("a new time alone rewrote the block:\n%s", again)
	}
	if _, changed := WithPulse(got, Render(viewmodel.Pulse{Counts: viewmodel.Counts{Deep: 1}, At: at})); !changed {
		t.Error("a different verdict did not rewrite the block")
	}
	// What the regeneration keeps is what WithPulse wrote.
	if kept := PageKeeping(got); string(kept) != string(got) {
		t.Errorf("PageKeeping dropped the pulse:\n%s", kept)
	}
	// A page the developer laid out with no markers is left alone.
	if mine, changed := WithPulse([]byte("# mine\n"), block); changed || string(mine) != "# mine\n" {
		t.Errorf("a page with no markers: %q %v", mine, changed)
	}
}

// Percentages are shown in steps, so a window's slow progress is not a change to commit.
func TestRenderRoundsToSteps(t *testing.T) {
	t.Parallel()
	mk := func(elapsed float64) string {
		return Render(viewmodel.Pulse{At: at, Budgets: []viewmodel.Budget{{Account: "a", Windows: []viewmodel.Use{{Name: "5h", Used: 0.5, Elapsed: elapsed, Reset: at.Add(time.Hour)}}}}})
	}
	if _, changed := WithPulse(append([]byte(PulseStart), append([]byte(mk(0.61)), PulseEnd...)...), mk(0.62)); changed {
		t.Error("61% to 62% elapsed rewrote the block")
	}
	if _, changed := WithPulse(append([]byte(PulseStart), append([]byte(mk(0.61)), PulseEnd...)...), mk(0.66)); !changed {
		t.Error("61% to 66% elapsed did not rewrite the block")
	}
}

func TestProfileLine(t *testing.T) {
	t.Parallel()
	p := viewmodel.Profile{InForce: "work", Choices: []string{"home", "work", "none", "off"}}
	linked := ProfileLine(p, func(c string) string { return "x://" + c })
	if want := "> **Profile** work, its projects go first · switch to [home](x://home) · [none](x://none) · [off](x://off)"; linked != want {
		t.Errorf("got  %s\nwant %s", linked, want)
	}
	p.InForce, p.Unknown = "none", "old"
	plain := ProfileLine(p, func(string) string { return "" })
	if want := "> **Profile** none, every project alike: the config has no profile \"old\" · set `profile` in [[Projects]] to `home`, `work`, `none`, `off`"; plain != want {
		t.Errorf("got  %s\nwant %s", plain, want)
	}

	// It goes above the pipeline, is replaced where it is, and a page with no pulse yet stays as it is.
	page, changed := PageWithProfile(Page(), linked)
	if changed {
		t.Errorf("an empty pulse got the line:\n%s", page)
	}
	page, _ = WithPulse(page, WithProfile(Render(viewmodel.Pulse{At: at}), linked))
	if !strings.Contains(string(page), "> [!success] AFK ok\n"+linked+"\n> **Pipeline** ") {
		t.Errorf("page:\n%s", page)
	}
	again, changed := PageWithProfile(page, plain)
	if !changed || string(again) != strings.Replace(string(page), linked, plain, 1) {
		t.Errorf("replaced (%v):\n%s", changed, again)
	}
}

func TestViewLine(t *testing.T) {
	t.Parallel()
	v := viewmodel.View{InForce: "work", Choices: []string{"home", "work", "none"}, Hidden: 2}
	line := ViewLine(v, func(c string) string { return "x://" + c })
	if want := "> **View** work, only its projects shown, 2 waiting on you hidden · switch to [home](x://home) · [none](x://none)"; line != want {
		t.Errorf("got  %s\nwant %s", line, want)
	}
	plain := ViewLine(viewmodel.View{InForce: "none", Unknown: "old", Choices: []string{"none"}}, func(string) string { return "" })
	if want := "> **View** none, every project shown: the config has no profile \"old\" · set `view` in [[Projects]] to `none`"; plain != want {
		t.Errorf("got  %s\nwant %s", plain, want)
	}
	if moot := ViewLine(viewmodel.View{InForce: "none", Choices: []string{"none"}}, nil); moot != "" {
		t.Errorf("nothing to choose: %q", moot)
	}

	// It goes between the profile and the pipeline, is replaced there, and leaves with its reason.
	block := WithProfile(Render(viewmodel.Pulse{At: at}), profilePrefix+"p")
	if WithView(block, "") != block {
		t.Error("no line changed the block")
	}
	with := WithView(block, line)
	if !strings.Contains(with, profilePrefix+"p\n"+line+"\n"+pipelinePrefix) {
		t.Errorf("block:\n%s", with)
	}
	page, _ := WithPulse(Page(), with)
	if again, changed := PageWithView(page, plain); !changed || string(again) != strings.Replace(string(page), line, plain, 1) {
		t.Errorf("replaced (%v):\n%s", changed, again)
	}
	if WithView(with, "") != block {
		t.Error("the line stays")
	}
}
