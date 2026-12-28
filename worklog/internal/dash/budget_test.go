package dash

import (
	"strings"
	"testing"
	"time"

	"github.com/charmbracelet/x/ansi"

	"github.com/firefly-engineering/quartermaster/internal/quota"
	"github.com/firefly-engineering/quartermaster/worklog/internal/viewmodel"
)

func TestQuotaBar(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		used    float64
		elapsed float64
		mark    bool
		width   int
		want    string
	}{
		// Width 20 (each cell is 5%, each eighth is 0.625%).
		{"w20 0% no mark", 0, 0, false, 20, "░░░░░░░░░░░░░░░░░░░░"},
		{"w20 0% with mark at 25%", 0, 0.25, true, 20, "░░░░░│░░░░░░░░░░░░░░"},
		{"w20 14% under 18% partial 6/8", 0.14, 0.18, true, 20, "██▊│░░░░░░░░░░░░░░░░"},
		{"w20 10% under 30%", 0.10, 0.30, true, 20, "██░░░░│░░░░░░░░░░░░░"},
		{"w20 50% at 50%", 0.50, 0.50, true, 20, "██████████│░░░░░░░░░"},
		{"w20 62% over 50% partial 3/8", 0.62, 0.50, true, 20, "██████████│█▍░░░░░░░"},
		{"w20 100% over 75%", 1.0, 0.75, true, 20, "███████████████│████"},
		{"w20 100% no mark", 1.0, 0, false, 20, "████████████████████"},
		{"w20 mark at start", 0.20, 0.0, true, 20, "│███░░░░░░░░░░░░░░░░"},
		{"w20 mark at end", 0.20, 1.0, true, 20, "████░░░░░░░░░░░░░░░│"},
		{"w20 clamped out of range", 1.5, -0.2, true, 20, "│███████████████████"},

		// Width 16 (each cell is 6.25%, each eighth is 0.78125%).
		{"w16 0% no mark", 0, 0, false, 16, "░░░░░░░░░░░░░░░░"},
		{"w16 partial 1/8", 1.0 / 128.0, 0.5, true, 16, "▏░░░░░░░│░░░░░░░"},
		{"w16 partial 4/8 under 50%", 0.28125, 0.5, true, 16, "████▌░░░│░░░░░░░"},
		{"w16 62% over 50% partial 7/8", 0.62, 0.5, true, 16, "████████│▉░░░░░░"},
		{"w16 100% over 25%", 1.0, 0.25, true, 16, "████│███████████"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := quotaBar(tt.used, tt.elapsed, tt.mark, tt.width)
			if got != tt.want {
				t.Errorf("quotaBar(%v, %v, %v, %d)\n got: %q\nwant: %q", tt.used, tt.elapsed, tt.mark, tt.width, got, tt.want)
			}
			if w := ansi.StringWidth(got); w != tt.width {
				t.Errorf("display width = %d, want %d (%q)", w, tt.width, got)
			}
		})
	}
}

func TestBarWidth(t *testing.T) {
	t.Parallel()
	tests := []struct {
		pane int
		want int
	}{
		{0, barDefaultWidth},
		{-1, barDefaultWidth},
		{20, barMinWidth},
		{48, barMinWidth},
		{80, 20},
		{120, 30},
		{160, barMaxWidth},
		{240, barMaxWidth},
	}
	for _, tt := range tests {
		if got := barWidth(tt.pane); got != tt.want {
			t.Errorf("barWidth(%d) = %d, want %d", tt.pane, got, tt.want)
		}
	}
}

func TestShortDuration(t *testing.T) {
	t.Parallel()
	tests := []struct {
		d    time.Duration
		want string
	}{
		{-5 * time.Minute, "0m"},
		{0, "0m"},
		{30 * time.Second, "<1m"},
		{time.Minute, "1m"},
		{45 * time.Minute, "45m"},
		{time.Hour, "1h"},
		{3*time.Hour + 25*time.Minute + 40*time.Second, "3h 25m"},
		{24 * time.Hour, "1d"},
		{4*24*time.Hour + 15*time.Hour, "4d 15h"},
		{5*24*time.Hour + 17*time.Hour + 24*time.Minute, "5d 17h"},
	}
	for _, tt := range tests {
		if got := shortDuration(tt.d); got != tt.want {
			t.Errorf("shortDuration(%v) = %q, want %q", tt.d, got, tt.want)
		}
	}
}

func TestBudgetsFitAt80Columns(t *testing.T) {
	t.Parallel()
	// Real message produced by quota.Meter when no claude reading is kept (~100 cells on one line).
	noReading := (quota.Meter{}).Budget(t.Context(), quota.Account{Name: "claude", Kind: quota.KindClaude}).Why
	if !strings.Contains(noReading, "worklog quota record --account claude") {
		t.Fatalf("unexpected quota.Meter message: %q", noReading)
	}
	failedMsg := "reading usage failed: token_command claude-token: usage endpoint answered HTTP 401"
	m := viewmodel.Model{
		Pulse: viewmodel.Pulse{
			At: now.Add(-time.Minute),
			Budgets: []viewmodel.Budget{
				{
					Account: "work",
					Over:    true,
					Taken:   now.Add(-5 * time.Minute),
					Failed:  failedMsg,
					Windows: []viewmodel.Use{
						{Name: "5h", Used: 0.62, Elapsed: 0.50, Reset: now.Add(2*time.Hour + 30*time.Minute)},
						{Name: "weekly", Used: 1.0, Elapsed: 0.75, Reset: now.Add(33 * time.Hour)},
					},
				},
				{
					Account: "antigravity",
					Pool:    "Claude and GPT models",
					Windows: []viewmodel.Use{
						{Name: "weekly", Used: 0.14, Elapsed: 0.18, Reset: now.Add(111 * time.Hour)},
						{Name: "5h", Used: 0},
					},
				},
				{Account: "claude", Unknown: noReading},
				{Account: "agy", Pool: "Gemini Models", Unknown: "agy not found"},
			},
		},
	}
	at80 := pageOf(m, now, 80).lines
	var joined strings.Builder
	for i, l := range at80 {
		if strings.Contains(l.text, "\n") {
			t.Errorf("line %d wraps internally: %q", i, l.text)
		}
		if w := ansi.StringWidth(l.text); w > 80 {
			t.Errorf("line %d exceeds 80 cells (%d): %q", i, w, l.text)
		}
		if strings.Contains(l.text, "…") {
			t.Errorf("line %d was cut at 80: %q", i, l.text)
		}
		if joined.Len() > 0 {
			joined.WriteByte(' ')
		}
		joined.WriteString(strings.TrimSpace(l.text))
	}
	// Wrapped reason lines keep every token of both long messages, never cut.
	flat := joined.String()
	for _, want := range []string{noReading, failedMsg} {
		if !strings.Contains(flat, want) {
			t.Errorf("80-column output dropped text from %q:\n%s", want, flat)
		}
	}
	// Every bar line at 80 matches the unlimited-width bar line.
	unlimited := pageOf(m, now, 0).lines
	var bars80, barsUnlimited []string
	for _, l := range at80 {
		if strings.Contains(l.text, "%") {
			bars80 = append(bars80, l.text)
		}
	}
	for _, l := range unlimited {
		if strings.Contains(l.text, "%") {
			barsUnlimited = append(barsUnlimited, l.text)
		}
	}
	if len(bars80) != len(barsUnlimited) {
		t.Fatalf("bar line count at 80 (%d) != unlimited (%d)", len(bars80), len(barsUnlimited))
	}
	for i := range bars80 {
		if bars80[i] != barsUnlimited[i] {
			t.Errorf("bar line %d differs at 80:\n got: %q\nwant: %q", i, bars80[i], barsUnlimited[i])
		}
	}
}

func TestBudgetsColorAndNoColor(t *testing.T) {
	t.Parallel()
	in := viewmodel.In{
		Pulse: viewmodel.Pulse{
			At: now.Add(-time.Minute),
			Budgets: []viewmodel.Budget{
				{
					Account: "work",
					Over:    true,
					Windows: []viewmodel.Use{
						{Name: "5h", Used: 0.62, Elapsed: 0.50, Reset: now.Add(2 * time.Hour)},
						{Name: "weekly", Used: 0.10, Elapsed: 0.30, Reset: now.Add(48 * time.Hour)},
					},
				},
				{
					Account: "personal",
					Windows: []viewmodel.Use{
						{Name: "5h", Used: 0.20, Elapsed: 0.40, Reset: now.Add(3 * time.Hour)},
					},
				},
				{Account: "agy", Unknown: "agy not found"},
			},
		},
	}
	read := func() (viewmodel.In, []error, error) { return in, nil, nil }
	clock := func() time.Time { return now }

	// Plain / NO_COLOR: no escape codes, and past-the-mark window is marked in text while under-mark is not.
	plainModel := started(t, Options{Read: read, Now: clock, Width: 80, Height: 24, Color: false})
	plainScreen := plainModel.screenText()
	if strings.Contains(plainScreen, "\x1b") {
		t.Fatalf("escape sequence in no-colour output:\n%q", plainScreen)
	}
	var overLine, underLine string
	for _, l := range strings.Split(plainScreen, "\n") {
		if strings.Contains(l, "62%") {
			overLine = l
		}
		if strings.Contains(l, "10%") {
			underLine = l
		}
	}
	if !strings.Contains(overLine, "past the mark") {
		t.Errorf("past-the-mark window lacks text marker: %q", overLine)
	}
	if strings.Contains(underLine, "past the mark") {
		t.Errorf("under-mark window marked past the mark: %q", underLine)
	}

	// Colour: account verdict drives line colour (green on pace, yellow over pace, dim unknown).
	colorModel := started(t, Options{Read: read, Now: clock, Width: 80, Height: 24, Color: true})
	var gotWork, gotPersonal, gotAgy string
	for _, l := range strings.Split(colorModel.screenText(), "\n") {
		switch {
		case strings.Contains(l, "work, ahead of pace"):
			gotWork = l
		case strings.Contains(l, "personal"):
			gotPersonal = l
		case strings.Contains(l, "agy: unknown"):
			gotAgy = l
		}
	}
	for name, line := range map[string]string{"work": gotWork, "personal": gotPersonal, "agy": gotAgy} {
		if !strings.Contains(line, "\x1b[") {
			t.Errorf("%s line not styled in colour mode: %q", name, line)
		}
	}
	if gotWork[:8] == gotPersonal[:8] {
		t.Errorf("over-pace and on-pace accounts share colour prefix: %q vs %q", gotWork, gotPersonal)
	}
	if gotAgy[:8] == gotPersonal[:8] || gotAgy[:8] == gotWork[:8] {
		t.Errorf("unknown account shares colour prefix: agy=%q work=%q personal=%q", gotAgy, gotWork, gotPersonal)
	}
}

func TestBudgetsKeptReadingAndEmptyWindows(t *testing.T) {
	t.Parallel()
	taken := now.Add(-15 * time.Minute)
	m := viewmodel.Model{
		Pulse: viewmodel.Pulse{
			At: now.Add(-time.Minute),
			Budgets: []viewmodel.Budget{
				{
					Account: "kept-only",
					Taken:   taken,
					Windows: []viewmodel.Use{{Name: "5h", Used: 0.1, Elapsed: 0.2, Reset: now.Add(4 * time.Hour)}},
				},
				{
					Account: "kept-failed",
					Taken:   taken,
					Failed:  "HTTP 401",
					Windows: []viewmodel.Use{{Name: "5h", Used: 0.1, Elapsed: 0.2, Reset: now.Add(4 * time.Hour)}},
				},
				{
					Account: "legacy-failed",
					Failed:  "timeout",
					Windows: []viewmodel.Use{{Name: "5h", Used: 0.1, Elapsed: 0.2, Reset: now.Add(4 * time.Hour)}},
				},
				{Account: "idle"},
			},
		},
	}
	var b strings.Builder
	for _, l := range pageOf(m, now, 0).lines {
		b.WriteString(l.text + "\n")
	}
	got := b.String()
	for _, want := range []string{
		"  kept-only (kept 15m old)\n",
		"  kept-failed (kept 15m old)\n    HTTP 401\n",
		"  legacy-failed (kept reading)\n    timeout\n",
		"  idle: no window used\n",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
	// Advancing the clock advances the kept reading's age.
	var later strings.Builder
	for _, l := range pageOf(m, now.Add(time.Hour), 0).lines {
		later.WriteString(l.text + "\n")
	}
	if !strings.Contains(later.String(), "  kept-only (kept 1h 15m old)\n") {
		t.Errorf("age did not advance with clock:\n%s", later.String())
	}
}

func TestBudgetsWindowResetPassed(t *testing.T) {
	t.Parallel()
	m := viewmodel.Model{
		Pulse: viewmodel.Pulse{
			At: now.Add(-2 * time.Hour),
			Budgets: []viewmodel.Budget{
				{
					Account: "work",
					Over:    true,
					Windows: []viewmodel.Use{
						{Name: "5h", Used: 0.90, Elapsed: 0.50, Reset: now.Add(-10 * time.Minute)},
						{Name: "exact", Used: 0.80, Elapsed: 0.50, Reset: now},
						{Name: "weekly", Used: 0.14, Elapsed: 0.18, Reset: now.Add(111 * time.Hour)},
					},
				},
			},
		},
	}
	var b strings.Builder
	for _, l := range pageOf(m, now, 80).lines {
		b.WriteString(l.text + "\n")
	}
	got := b.String()
	for _, want := range []string{
		"    5h      reset since the reading\n",
		"    exact   reset since the reading\n",
		"    weekly  ██▊│░░░░░░░░░░░░░░░░   14%  4d 15h\n",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
	for _, line := range strings.Split(got, "\n") {
		if strings.Contains(line, "reset since the reading") {
			if strings.ContainsAny(line, "█░│%") || strings.Contains(line, "past the mark") || strings.Contains(line, "0m") {
				t.Errorf("reset-passed window still shows stale bar or marker: %q", line)
			}
		}
	}
}
