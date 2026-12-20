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
	}{
		{"no window", nil, now, 0, OnPace},
		{"used exactly the elapsed share", []Window{win("5h", 0.5, 150*time.Minute)}, now, 0, OnPace},
		{"just over", []Window{win("5h", 0.51, 150*time.Minute)}, now, 0, Over},
		{"just over, within the margin", []Window{win("5h", 0.51, 150*time.Minute)}, now, 0.02, OnPace},
		{"at the margin", []Window{win("5h", 0.6, 150*time.Minute)}, now, 0.1, OnPace},
		{"no reset time", []Window{{Name: "5h", Used: 0.99, Len: 5 * time.Hour}}, now, 0, OnPace},
		{"just reset", []Window{win("5h", 0.01, 5*time.Hour)}, now, 0, Over},
		{"just reset and unused", []Window{win("5h", 0, 5*time.Hour)}, now, 0, OnPace},
		{"several windows, all on pace", []Window{win("5h", 0.4, 150*time.Minute), win("weekly", 0.1, 6*24*time.Hour)}, now, 0, OnPace},
		{"several windows, the weekly over", []Window{win("5h", 0.4, 150*time.Minute), win("weekly", 0.5, 6*24*time.Hour)}, now, 0, Over},
		{"several windows, the 5h over", []Window{win("5h", 0.9, 150*time.Minute), win("weekly", 0.1, 3*24*time.Hour)}, now, 0, Over},
		{"a reading from before the reset", []Window{win("5h", 0.9, -time.Minute)}, now.Add(-time.Hour), 0, Unknown},
		{"before the reset, but another window is over", []Window{win("5h", 0.9, -time.Minute), win("weekly", 0.9, 3*24*time.Hour)}, now.Add(-time.Hour), 0, Over},
		{"before the reset, the other on pace", []Window{win("5h", 0.9, -time.Minute), win("weekly", 0.1, 3*24*time.Hour)}, now.Add(-time.Hour), 0, Unknown},
		{"taken after the reset", []Window{win("5h", 0.9, -time.Minute)}, now, 0, OnPace},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := Evaluate(tt.windows, tt.taken, now, tt.margin); got.State != tt.want {
				t.Errorf("Evaluate = %v (%s), want %v", got.State, got.Why, tt.want)
			}
		})
	}
}

func TestEvaluateWhyNamesTheWindow(t *testing.T) {
	t.Parallel()
	got := Evaluate([]Window{win("weekly", 0.5, 6*24*time.Hour)}, now, now, 0)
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
	if b.State != OnPace || len(b.Windows) != 1 {
		t.Fatalf("budget = %+v", b)
	}
	u := b.Windows[0]
	if u.Name != Window5h || u.Used != 0.4 || u.Elapsed != 0.5 || !u.Reset.Equal(now.Add(150*time.Minute)) {
		t.Errorf("use = %+v", u)
	}
	if b := (Meter{Dir: t.TempDir(), Now: m.Now}).Budget(t.Context(), Account{Name: "claude", Kind: KindClaude}); b.State != Unknown || len(b.Windows) != 0 {
		t.Errorf("unreadable budget = %+v", b)
	}
	// A reading of the window before its reset is no use of this one.
	later := Meter{Dir: dir, Now: func() time.Time { return now.Add(3 * time.Hour) }}
	if b := later.Budget(t.Context(), Account{Name: "claude", Kind: KindClaude}); b.State != Unknown || len(b.Windows) != 0 {
		t.Errorf("stale budget = %+v", b)
	}
}
