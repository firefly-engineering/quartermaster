package quota

import (
	"context"
	"embed"
	"errors"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/firefly-engineering/quartermaster/internal/exectest"
)

// Embedded, not read from disk: a file the test opens by a relative path keys Go's test cache
// by its path in the checkout, so every fresh jj workspace would re-run this package.
//
//go:embed testdata
var fixtures embed.FS

var now = time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)

// win is a window of length name that renews in left, with used spent.
func win(name string, used float64, left time.Duration) Window {
	l, _ := Length(name)
	return Window{Name: name, Used: used, Len: l, Reset: now.Add(left)}
}

func TestEvaluate(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		windows []Window
		taken   time.Time
		margin  float64
		want    State
		grace   float64
	}{
		{"no window", nil, now, 0, OnPace, 0},
		{"used exactly the elapsed share", []Window{win("5h", 0.5, 150*time.Minute)}, now, 0, OnPace, 0},
		{"just over", []Window{win("5h", 0.51, 150*time.Minute)}, now, 0, Over, 0},
		{"just over, within the margin", []Window{win("5h", 0.51, 150*time.Minute)}, now, 0.02, OnPace, 0},
		{"at the margin", []Window{win("5h", 0.6, 150*time.Minute)}, now, 0.1, OnPace, 0},
		{"no reset time", []Window{{Name: "5h", Used: 0.99, Len: 5 * time.Hour}}, now, 0, OnPace, 0},
		{"just reset", []Window{win("5h", 0.01, 5*time.Hour)}, now, 0, Over, 0},
		{"just reset and unused", []Window{win("5h", 0, 5*time.Hour)}, now, 0, OnPace, 0},
		{"several windows, all on pace", []Window{win("5h", 0.4, 150*time.Minute), win("weekly", 0.1, 6*24*time.Hour)}, now, 0, OnPace, 0},
		{"several windows, the weekly over", []Window{win("5h", 0.4, 150*time.Minute), win("weekly", 0.5, 6*24*time.Hour)}, now, 0, Over, 0},
		{"several windows, the 5h over", []Window{win("5h", 0.9, 150*time.Minute), win("weekly", 0.1, 3*24*time.Hour)}, now, 0, Over, 0},
		{"a reading from before the reset", []Window{win("5h", 0.9, -time.Minute)}, now.Add(-time.Hour), 0, Unknown, 0},
		{"before the reset, but another window is over", []Window{win("5h", 0.9, -time.Minute), win("weekly", 0.9, 3*24*time.Hour)}, now.Add(-time.Hour), 0, Over, 0},
		{"before the reset, the other on pace", []Window{win("5h", 0.9, -time.Minute), win("weekly", 0.1, 3*24*time.Hour)}, now.Add(-time.Hour), 0, Unknown, 0},
		{"taken after the reset", []Window{win("5h", 0.9, -time.Minute)}, now, 0, OnPace, 0},
		{"under the floor, nothing elapsed", []Window{win("5h", 0.01, 5*time.Hour)}, now, 0, OnPace, 0.05},
		{"at the floor", []Window{win("5h", 0.05, 5*time.Hour)}, now, 0, OnPace, 0.05},
		{"over the floor, nothing elapsed", []Window{win("5h", 0.06, 5*time.Hour)}, now, 0, Over, 0.05},
		{"the floor does not add to the margin", []Window{win("5h", 0.08, 5*time.Hour)}, now, 0.05, Over, 0.05},
		{"past the floor, on the line", []Window{win("5h", 0.5, 150*time.Minute)}, now, 0, OnPace, 0.05},
		{"past the floor, just over", []Window{win("5h", 0.51, 150*time.Minute)}, now, 0, Over, 0.05},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := Evaluate(tt.windows, tt.taken, now, tt.margin, tt.grace); got.State != tt.want {
				t.Errorf("Evaluate = %v (%s), want %v", got.State, got.Why, tt.want)
			}
		})
	}
}

func TestEvaluateWhyNamesTheWindow(t *testing.T) {
	t.Parallel()
	got := Evaluate([]Window{win("weekly", 0.5, 6*24*time.Hour)}, now, now, 0, 0)
	if got.State != Over || !strings.Contains(got.Why, "weekly") || !strings.Contains(got.Why, "50% used") {
		t.Errorf("Evaluate = %+v", got)
	}
}

func TestParseAgy(t *testing.T) {
	t.Parallel()
	out, err := fixtures.ReadFile("testdata/agy-usage.json")
	if err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		pool    string
		want    int // windows
		wantErr bool
	}{
		{"", 4, false},
		{"Gemini Models", 2, false},
		{"Claude and GPT models", 2, false},
		{"Nope", 0, true},
	}
	for _, tt := range tests {
		ws, err := ParseAgy(out, tt.pool)
		if (err != nil) != tt.wantErr || len(ws) != tt.want {
			t.Errorf("ParseAgy(%q) = %d windows, %v", tt.pool, len(ws), err)
		}
	}
	ws, _ := ParseAgy(out, "Gemini Models")
	if ws[0].Name != WindowWeekly || ws[0].Len != 7*24*time.Hour || ws[0].Used < 0.016 || ws[0].Used > 0.017 ||
		!ws[0].Reset.Equal(time.Date(2026, 12, 22, 20, 5, 23, 0, time.UTC)) {
		t.Errorf("weekly = %+v", ws[0])
	}
	if ws, _ := ParseAgy(out, "Claude and GPT models"); !ws[0].Reset.IsZero() {
		t.Errorf("an unused bucket has a reset time: %+v", ws[0])
	}
	if _, err := ParseAgy([]byte("not json"), ""); err == nil {
		t.Error("garbage parsed")
	}
}

const sample = `{"model":{"id":"x"},"rate_limits":{"five_hour":{"used_percentage":23.5,"resets_at":1766188800},"seven_day":{"used_percentage":41.2,"resets_at":1766620800}}}`

func TestParseStatusline(t *testing.T) {
	t.Parallel()
	ws, ok := ParseStatusline([]byte(sample))
	if !ok || len(ws) != 2 {
		t.Fatalf("ParseStatusline = %v, %v", ws, ok)
	}
	if ws[0].Name != Window5h || ws[0].Used != 0.235 || ws[0].Reset.Unix() != 1766188800 || ws[0].Len != 5*time.Hour {
		t.Errorf("five_hour = %+v", ws[0])
	}
	if ws[1].Name != WindowWeekly || ws[1].Used < 0.411 || ws[1].Used > 0.413 {
		t.Errorf("seven_day = %+v", ws[1])
	}
	one, ok := ParseStatusline([]byte(`{"rate_limits":{"seven_day":{"used_percentage":10,"resets_at":1766620800}}}`))
	if !ok || len(one) != 1 || one[0].Name != WindowWeekly {
		t.Errorf("one window = %v, %v", one, ok)
	}
	for _, in := range []string{"", "garbage", "[]", `{}`, `{"rate_limits":{}}`, `{"rate_limits":"x"}`, `{"rate_limits":{"five_hour":{}}}`} {
		if ws, ok := ParseStatusline([]byte(in)); ok {
			t.Errorf("ParseStatusline(%q) = %v", in, ws)
		}
	}
}

func TestRecordAndLoad(t *testing.T) {
	t.Parallel()
	dir := filepath.Join(t.TempDir(), "cache")
	if _, err := Load(dir, "claude"); !errors.Is(err, ErrNoReading) {
		t.Fatalf("Load before = %v", err)
	}
	if err := Record(dir, "claude", []byte(sample), now); err != nil {
		t.Fatal(err)
	}
	r, err := Load(dir, "claude")
	if err != nil || !r.Taken.Equal(now) || len(r.Windows) != 2 || r.Windows[0].Used != 0.235 {
		t.Fatalf("Load = %+v, %v", r, err)
	}
	// Garbage and a status line with no usage keep the reading.
	for _, in := range []string{"garbage", `{"model":{}}`} {
		if err := Record(dir, "claude", []byte(in), now.Add(time.Hour)); err != nil {
			t.Fatal(err)
		}
	}
	if r2, _ := Load(dir, "claude"); !r2.Taken.Equal(now) {
		t.Errorf("garbage replaced the reading: %+v", r2)
	}
	if _, err := Load(dir, "other"); !errors.Is(err, ErrNoReading) {
		t.Errorf("another account's reading: %v", err)
	}
	if err := Record("", "claude", []byte(sample), now); err != nil {
		t.Errorf("no dir: %v", err)
	}
}

func TestMeter(t *testing.T) {
	t.Parallel()
	out, _ := fixtures.ReadFile("testdata/agy-usage.json")
	agy := func(ctx context.Context) ([]byte, error) { return out, nil }
	// 2026-12-19 12:00: the Gemini 5h window resets at 23:12, so it is 3.5% elapsed; weekly 98% remains.
	m := Meter{Agy: agy, Now: func() time.Time { return now }}
	if v := m.Pace(t.Context(), Account{Name: "antigravity", Kind: KindAntigravity, Pool: "Gemini Models"}); v.State != OnPace {
		t.Errorf("agy = %+v", v)
	}
	failing := Meter{Agy: func(context.Context) ([]byte, error) { return nil, errors.New("boom") }, Now: m.Now}
	if v := failing.Pace(t.Context(), Account{Name: "antigravity", Kind: KindAntigravity}); v.State != Unknown || !strings.Contains(v.Why, "boom") {
		t.Errorf("failing agy = %+v", v)
	}
	if v := (Meter{}).Pace(t.Context(), Account{Name: "a", Kind: KindAntigravity}); v.State != Unknown {
		t.Errorf("no agy = %+v", v)
	}
	dir := t.TempDir()
	cm := Meter{Dir: dir, Now: func() time.Time { return now }}
	if v := cm.Pace(t.Context(), Account{Name: "claude", Kind: KindClaude}); v.State != Unknown {
		t.Errorf("no reading = %+v", v)
	}
	// 5h window resets in 2.5h with 80% used: over.
	in := `{"rate_limits":{"five_hour":{"used_percentage":80,"resets_at":` + itoa(now.Add(150*time.Minute).Unix()) + `}}}`
	if err := Record(dir, "claude", []byte(in), now); err != nil {
		t.Fatal(err)
	}
	if v := cm.Pace(t.Context(), Account{Name: "claude", Kind: KindClaude}); v.State != Over {
		t.Errorf("claude = %+v", v)
	}
	later := Meter{Dir: dir, Now: func() time.Time { return now.Add(3 * time.Hour) }}
	if v := later.Pace(t.Context(), Account{Name: "claude", Kind: KindClaude}); v.State != Unknown {
		t.Errorf("stale reading = %+v", v)
	}
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }

func TestCacheDir(t *testing.T) {
	t.Parallel()
	if got := CacheDir("", "/home/u"); got != "/home/u/.cache/quartermaster/worklog" {
		t.Errorf("got %q", got)
	}
	if got := CacheDir("/x", "/home/u"); got != "/x/quartermaster/worklog" {
		t.Errorf("got %q", got)
	}
	if got := CacheDir("rel", ""); got != "" {
		t.Errorf("got %q", got)
	}
}

// A budget keeps the windows its verdict was judged from, each use against its elapsed time.
func TestMeterBudget(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	in := `{"rate_limits":{"five_hour":{"used_percentage":40,"resets_at":` + itoa(now.Add(150*time.Minute).Unix()) + `}}}`
	if err := Record(dir, "claude", []byte(in), now); err != nil {
		t.Fatal(err)
	}
	m := Meter{Dir: dir, Now: func() time.Time { return now }}
	b := m.Budget(t.Context(), Account{Name: "claude", Kind: KindClaude})
	if b.State != OnPace || len(b.Windows) != 1 || b.Source != SourceKept || b.Age != 0 || !b.Taken.Equal(now) {
		t.Fatalf("budget = %+v", b)
	}
	u := b.Windows[0]
	if u.Name != Window5h || u.Used != 0.4 || u.Elapsed != 0.5 || !u.Reset.Equal(now.Add(150*time.Minute)) {
		t.Errorf("use = %+v", u)
	}
	if b := (Meter{Dir: t.TempDir(), Now: m.Now}).Budget(t.Context(), Account{Name: "claude", Kind: KindClaude}); b.State != Unknown || len(b.Windows) != 0 || b.Source != "" {
		t.Errorf("unreadable budget = %+v", b)
	}
	// A reading of the window before its reset is no use of this one, though its source and age are still known.
	later := Meter{Dir: dir, Now: func() time.Time { return now.Add(3 * time.Hour) }}
	if b := later.Budget(t.Context(), Account{Name: "claude", Kind: KindClaude}); b.State != Unknown || len(b.Windows) != 0 || b.Source != SourceKept || b.Age != 3*time.Hour {
		t.Errorf("stale budget = %+v", b)
	}
	// agy usage reports SourceAgy and zero age when it succeeds, and empty source when it fails.
	agyOut, _ := fixtures.ReadFile("testdata/agy-usage.json")
	if b := (Meter{Agy: func(context.Context) ([]byte, error) { return agyOut, nil }, Now: m.Now}).Budget(t.Context(), Account{Name: "antigravity", Kind: KindAntigravity, Pool: "Gemini Models"}); b.State != OnPace || b.Source != SourceAgy || b.Age != 0 || !b.Taken.IsZero() {
		t.Errorf("agy budget = %+v", b)
	}
	if b := (Meter{Agy: func(context.Context) ([]byte, error) { return nil, errors.New("boom") }, Now: m.Now}).Budget(t.Context(), Account{Name: "antigravity", Kind: KindAntigravity}); b.State != Unknown || b.Source != "" {
		t.Errorf("failing agy budget = %+v", b)
	}
}

func TestMeterUsageCommand(t *testing.T) {
	t.Parallel()
	statusJSON := func(pct float64, reset time.Time) []byte {
		return []byte(`{"rate_limits":{"five_hour":{"used_percentage":` +
			strconv.FormatFloat(pct, 'f', -1, 64) + `,"resets_at":` + itoa(reset.Unix()) + `}}}`)
	}
	reset := now.Add(150 * time.Minute) // 50% elapsed

	t.Run("good output becomes the reading", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		calls := 0
		m := Meter{
			Dir: dir,
			Now: func() time.Time { return now },
			Claude: map[string]Runner{
				"claude": {Source: SourceUsageCommand, Run: func(context.Context) ([]byte, error) {
					calls++
					return statusJSON(25, reset), nil
				}},
			},
		}
		b := m.Budget(t.Context(), Account{Name: "claude", Kind: KindClaude})
		if calls != 1 || b.State != OnPace || len(b.Windows) != 1 || b.Windows[0].Used != 0.25 || b.Source != SourceUsageCommand || b.Age != 0 || !b.Taken.IsZero() {
			t.Fatalf("calls=%d budget=%+v", calls, b)
		}
		r, err := Load(dir, "claude")
		if err != nil || !r.Taken.Equal(now) || len(r.Windows) != 1 || r.Windows[0].Used != 0.25 {
			t.Errorf("kept reading = %+v, %v", r, err)
		}
	})

	t.Run("failing command falls back to kept reading", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name string
			run  func(context.Context) ([]byte, error)
		}{
			{"error", func(context.Context) ([]byte, error) { return nil, errors.New("token expired") }},
			{"unparsable", func(context.Context) ([]byte, error) { return []byte("not json"), nil }},
			{"no windows", func(context.Context) ([]byte, error) { return []byte(`{"rate_limits":{}}`), nil }},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				dir := t.TempDir()
				taken := now.Add(-5 * time.Minute)
				if err := Record(dir, "claude", statusJSON(80, reset), taken); err != nil {
					t.Fatal(err)
				}
				m := Meter{
					Dir:    dir,
					Now:    func() time.Time { return now },
					Claude: map[string]Runner{"claude": {Source: SourceUsageCommand, Run: tc.run}},
				}
				b := m.Budget(t.Context(), Account{Name: "claude", Kind: KindClaude})
				if b.State != Over || len(b.Windows) != 1 || b.Windows[0].Used != 0.8 || b.Source != SourceKept || b.Age != 5*time.Minute || !b.Taken.Equal(taken) || b.Failed == "" {
					t.Fatalf("budget = %+v, want Over from kept reading", b)
				}
				if r, err := Load(dir, "claude"); err != nil || !r.Taken.Equal(taken) {
					t.Errorf("kept reading changed: %+v, %v", r, err)
				}
			})
		}
	})

	t.Run("failing command with nothing kept is unknown with the reason", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name    string
			timeout time.Duration
			run     func(context.Context) ([]byte, error)
			wantWhy string
		}{
			{
				name:    "command error",
				run:     func(context.Context) ([]byte, error) { return nil, errors.New("keychain locked") },
				wantWhy: "keychain locked",
			},
			{
				name:    "unparsable output",
				run:     func(context.Context) ([]byte, error) { return []byte("garbage"), nil },
				wantWhy: "rate_limits",
			},
			{
				name:    "timeout",
				timeout: 20 * time.Millisecond,
				run: func(ctx context.Context) ([]byte, error) {
					<-ctx.Done()
					return nil, ctx.Err()
				},
				wantWhy: context.DeadlineExceeded.Error(),
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				m := Meter{
					Dir:            t.TempDir(),
					Now:            func() time.Time { return now },
					CommandTimeout: tc.timeout,
					Claude:         map[string]Runner{"claude": {Source: SourceUsageCommand, Run: tc.run}},
				}
				b := m.Budget(t.Context(), Account{Name: "claude", Kind: KindClaude})
				if b.State != Unknown || len(b.Windows) != 0 || b.Source != "" || !strings.Contains(b.Why, tc.wantWhy) {
					t.Errorf("budget = %+v, want Unknown containing %q", b, tc.wantWhy)
				}
			})
		}
	})

	t.Run("failing command with stale kept reading includes failure reason", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		if err := Record(dir, "claude", statusJSON(20, now.Add(-time.Minute)), now.Add(-time.Hour)); err != nil {
			t.Fatal(err)
		}
		m := Meter{
			Dir: dir,
			Now: func() time.Time { return now },
			Claude: map[string]Runner{
				"claude": {Source: SourceUsageCommand, Run: func(context.Context) ([]byte, error) { return nil, errors.New("token expired") }},
			},
		}
		b := m.Budget(t.Context(), Account{Name: "claude", Kind: KindClaude})
		if b.State != Unknown || b.Source != SourceKept || b.Age != time.Hour || !strings.Contains(b.Why, "token expired") {
			t.Errorf("budget = %+v, want Unknown mentioning token expired", b)
		}
	})

	t.Run("reading younger than a minute skips the command", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		if err := Record(dir, "claude", statusJSON(30, reset), now.Add(-30*time.Second)); err != nil {
			t.Fatal(err)
		}
		calls := 0
		m := Meter{
			Dir: dir,
			Now: func() time.Time { return now },
			Claude: map[string]Runner{
				"claude": {Source: SourceUsageCommand, Run: func(context.Context) ([]byte, error) {
					calls++
					return statusJSON(90, reset), nil
				}},
			},
		}
		b := m.Budget(t.Context(), Account{Name: "claude", Kind: KindClaude})
		if calls != 0 || b.State != OnPace || len(b.Windows) != 1 || b.Windows[0].Used != 0.3 || b.Source != SourceKept || b.Age != 30*time.Second {
			t.Fatalf("calls=%d budget=%+v, want command skipped and 30%% kept", calls, b)
		}

		// At one minute old, the command runs and replaces the kept reading.
		m.Now = func() time.Time { return now.Add(30 * time.Second) }
		b = m.Budget(t.Context(), Account{Name: "claude", Kind: KindClaude})
		if calls != 1 || b.State != Over || len(b.Windows) != 1 || b.Windows[0].Used != 0.9 || b.Source != SourceUsageCommand || b.Age != 0 {
			t.Fatalf("at 1m: calls=%d budget=%+v, want command run and 90%%", calls, b)
		}
	})

	t.Run("account with no usage_command behaves as before", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		calls := 0
		m := Meter{
			Dir: dir,
			Now: func() time.Time { return now },
			Claude: map[string]Runner{
				"other": {Source: SourceUsageCommand, Run: func(context.Context) ([]byte, error) {
					calls++
					return statusJSON(10, reset), nil
				}},
			},
		}
		b := m.Budget(t.Context(), Account{Name: "claude", Kind: KindClaude})
		if calls != 0 || b.State != Unknown || !strings.Contains(b.Why, "worklog quota record --account claude") {
			t.Errorf("calls=%d budget=%+v", calls, b)
		}
	})
}

func TestCommandRunner(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	writeScript := func(name, body string) string {
		p := filepath.Join(dir, name)
		if err := exectest.WriteScript(p, body); err != nil {
			t.Fatal(err)
		}
		return p
	}
	okScript := writeScript("ok", `printf '{"rate_limits":{"five_hour":{"used_percentage":11,"resets_at":1797857400}}}'`+"\n")
	failScript := writeScript("fail", "echo 'token expired' >&2\nexit 1\n")
	slowScript := writeScript("slow", "exec sleep 5\n")
	look := func(name string) (string, error) {
		if filepath.IsAbs(name) {
			return name, nil
		}
		return "", errors.New("not found: " + name)
	}

	r := CommandRunner([]string{okScript}, look, nil)
	if r.Source != SourceUsageCommand {
		t.Fatalf("source = %q, want %q", r.Source, SourceUsageCommand)
	}
	out, err := r.Run(t.Context())
	if err != nil || !strings.Contains(string(out), `"used_percentage":11`) {
		t.Fatalf("ok: out=%q err=%v", out, err)
	}
	if _, err := CommandRunner([]string{failScript}, look, nil).Run(t.Context()); err == nil || !strings.Contains(err.Error(), "token expired") {
		t.Errorf("fail: err=%v, want token expired", err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	if _, err := CommandRunner([]string{slowScript}, look, nil).Run(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("slow: err=%v, want DeadlineExceeded", err)
	}
	if _, err := CommandRunner([]string{"missing"}, look, nil).Run(t.Context()); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Errorf("missing: err=%v", err)
	}

	// Budget.Origin omits command stderr/stdout from failing usage_command while Failed keeps it for the pulse.
	cacheDir := t.TempDir()
	reset := now.Add(150 * time.Minute)
	kept := `{"rate_limits":{"five_hour":{"used_percentage":10,"resets_at":` + itoa(reset.Unix()) + `}}}`
	if err := Record(cacheDir, "claude", []byte(kept), now.Add(-5*time.Minute)); err != nil {
		t.Fatal(err)
	}
	m := Meter{
		Dir:    cacheDir,
		Now:    func() time.Time { return now },
		Claude: map[string]Runner{"claude": CommandRunner([]string{failScript}, look, nil)},
	}
	b := m.Budget(t.Context(), Account{Name: "claude", Kind: KindClaude})
	if !strings.Contains(b.Failed, "token expired") {
		t.Errorf("Failed = %q, want stderr for pulse", b.Failed)
	}
	if got := b.Origin(); !strings.HasPrefix(got, "kept reading (5m0s old); reading usage failed: ") ||
		!strings.Contains(got, "exited non-zero") || strings.Contains(got, "token expired") {
		t.Errorf("Origin() = %q, want safe failure without stderr", got)
	}
}
