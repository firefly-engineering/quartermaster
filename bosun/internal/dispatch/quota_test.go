package dispatch

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/firefly-engineering/quartermaster/bosun/internal/automerge"
	"github.com/firefly-engineering/quartermaster/bosun/internal/worklog"
	"github.com/firefly-engineering/quartermaster/internal/quota"
	"github.com/firefly-engineering/quartermaster/internal/tracker/trackertest"
)

var quotaNow = time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)

// quotaRituals routes the project tier (design) to the antigravity harness, and every other
// tier to claude: two accounts, and agy's has two pools.
var quotaRituals = worklog.Rituals{
	Tiers: map[string]string{"default": "claude", tier: "agy", "research": "agyother"},
	Harnesses: map[string]worklog.Harness{
		"claude":   {Kind: "claude", Account: "claude"},
		"agy":      {Kind: "antigravity", Account: "antigravity", Pool: "Gemini Models"},
		"agyother": {Kind: "antigravity", Account: "antigravity", Pool: "Claude and GPT models"},
	},
}

// agyUsage is `agy usage --json` with the Gemini pool's 5h window at used, resetting in 2.5h (half
// elapsed), and the other pool untouched.
func agyUsage(used float64) []byte {
	return fmt.Appendf(nil, `{"command":{"name":"usage","data":{"groups":[
{"name":"Gemini Models","buckets":[{"id":"g5","window":"5h","remaining_fraction":%g,"reset_time":%q}]},
{"name":"Claude and GPT models","buckets":[{"id":"c5","window":"5h","remaining_fraction":1}]}]}}}`,
		1-used, quotaNow.Add(150*time.Minute).Format(time.RFC3339))
}

// quotaMeter has agy report out (or fail) and, when claudeUsed is set, a claude reading of that
// fraction of the 5h window, taken now and resetting in 2.5h.
func quotaMeter(t *testing.T, agy []byte, agyErr error, claudeUsed *float64) quota.Meter {
	t.Helper()
	dir := t.TempDir()
	if claudeUsed != nil {
		in := fmt.Sprintf(`{"rate_limits":{"five_hour":{"used_percentage":%g,"resets_at":%d}}}`, *claudeUsed*100, quotaNow.Add(150*time.Minute).Unix())
		if err := quota.Record(dir, "claude", []byte(in), quotaNow); err != nil {
			t.Fatal(err)
		}
	}
	return quota.Meter{Dir: dir, Now: func() time.Time { return quotaNow },
		Agy: func(context.Context) ([]byte, error) { return agy, agyErr }}
}

func frac(f float64) *float64 { return &f }

func TestQuotaHoldsAnAccountAheadOfPace(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		meter      quota.Meter
		want       []string
		raised     string // the quota event kind raised, "" for none
		cleared    []string
		reportHas  string
		reportNone string
	}{
		{"claude ahead of pace: its tier is held, agy's goes", quotaMeter(t, agyUsage(0.1), nil, frac(0.8)),
			[]string{"dispatch a-1 fresh"}, "quota-claude", []string{"quota-antigravity"}, "held back", ""},
		{"agy's pool ahead of pace: its tier is held, claude's goes", quotaMeter(t, agyUsage(0.9), nil, frac(0.1)),
			[]string{"dispatch b-1 fresh"}, "quota-antigravity", []string{"quota-claude"}, "held back", ""},
		{"both on pace: both go and the events clear", quotaMeter(t, agyUsage(0.5), nil, frac(0.5)),
			[]string{"dispatch a-1 fresh", "dispatch b-1 fresh"}, "", []string{"quota-claude", "quota-antigravity"}, "", "held"},
		{"both ahead: nothing goes", quotaMeter(t, agyUsage(0.9), nil, frac(0.9)), nil, "quota-claude", nil, "held back", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := trackertest.New(t)
			f.Add(ready("o/a", 1)) // tier design: agy
			f.Add(ready("o/b", 1)) // no tier: claude
			cfg := ghCfg(9, "o/a", "o/b")
			b := cfg.Projects["o/b"]
			b.Dispatch.Tier = ""
			cfg.Projects["o/b"] = b
			n := &notes{}
			var out strings.Builder
			s := newSink()
			p := Pass{Notes: n, GitHub: f, Out: &out, Events: s, Quota: tt.meter, Rituals: quotaRituals}
			if err := p.Run(t.Context(), cfg); err != nil {
				t.Fatal(err)
			}
			if got := dispatched(n); !slices.Equal(got, tt.want) {
				t.Errorf("dispatches %q, want %q", got, tt.want)
			}
			quotaEvents := 0
			for k := range s.raised {
				if strings.HasPrefix(k, "quota-") {
					quotaEvents++
				}
			}
			if tt.raised == "" && quotaEvents != 0 || tt.raised != "" && s.raised[tt.raised+" "] == "" {
				t.Errorf("raised %v, want %q", s.raised, tt.raised)
			}
			if tt.raised != "" && !strings.Contains(s.raised[tt.raised+" "], "ahead of pace") {
				t.Errorf("title %q", s.raised[tt.raised+" "])
			}
			for _, c := range tt.cleared {
				if !s.cleared[c+" "] {
					t.Errorf("cleared %v, want %q", s.cleared, c)
				}
			}
			if tt.reportHas != "" && !strings.Contains(out.String(), tt.reportHas) || tt.reportNone != "" && strings.Contains(out.String(), tt.reportNone) {
				t.Errorf("report:\n%s", &out)
			}
		})
	}
}

// A pool of an account ahead of pace holds only the harnesses that draw on that pool.
func TestQuotaPoolsAreSeparate(t *testing.T) {
	t.Parallel()
	f := trackertest.New(t)
	f.Add(ready("o/a", 1))
	f.Add(ready("o/b", 1))
	cfg := ghCfg(9, "o/a", "o/b")
	b := cfg.Projects["o/b"]
	b.Dispatch.Tier = "research" // the other pool, which is untouched
	cfg.Projects["o/b"] = b
	n := &notes{}
	p := Pass{Notes: n, GitHub: f, Out: &strings.Builder{}, Quota: quotaMeter(t, agyUsage(0.9), nil, frac(0.1)), Rituals: quotaRituals}
	if err := p.Run(t.Context(), cfg); err != nil {
		t.Fatal(err)
	}
	if got := dispatched(n); !slices.Equal(got, []string{"dispatch b-1 fresh"}) {
		t.Errorf("dispatches %q", got)
	}
}

// Usage that cannot be read holds nothing, says so once per account, and leaves the event as it is.
func TestQuotaUnknownDispatches(t *testing.T) {
	t.Parallel()
	f := trackertest.New(t)
	f.Add(ready("o/a", 1))
	f.Add(ready("o/b", 1))
	f.Add(ready("o/b", 2))
	cfg := ghCfg(9, "o/a", "o/b")
	b := cfg.Projects["o/b"]
	b.Dispatch.Tier = ""
	cfg.Projects["o/b"] = b
	n := &notes{}
	var out strings.Builder
	s := newSink()
	// agy fails, and claude has no reading.
	p := Pass{Notes: n, GitHub: f, Out: &out, Events: s, Rituals: quotaRituals,
		Quota: quotaMeter(t, nil, errors.New("agy: not logged in"), nil)}
	if err := p.Run(t.Context(), cfg); err != nil {
		t.Fatal(err)
	}
	if got := dispatched(n); len(got) != 3 {
		t.Errorf("dispatches %q, want all three", got)
	}
	if got := strings.Count(out.String(), "quota of claude unknown"); got != 1 {
		t.Errorf("claude's unknown said %d times:\n%s", got, &out)
	}
	if got := strings.Count(out.String(), "quota of antigravity"); got != 2 { // one line per pool read
		t.Errorf("agy's unknown said %d times:\n%s", got, &out)
	}
	for k := range s.raised {
		if strings.HasPrefix(k, "quota-") {
			t.Errorf("raised %v", s.raised)
		}
	}
	for k := range s.cleared {
		if strings.HasPrefix(k, "quota-") {
			t.Errorf("cleared %v: usage unknown changes no event", s.cleared)
		}
	}
}

// An unblock is held like a pick, and nothing running is stopped.
func TestQuotaHoldsUnblock(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		used float64
		want []string
	}{{0.9, nil}, {0.1, []string{"dispatch r-5 fresh instruction"}}} {
		n := &notes{day: worklog.Day{Items: []worklog.Item{inReview("o/r", "r-5", 5)}}}
		rv := &reviews{prs: map[string][]automerge.Open{"o/r": {pr(5, "sha1")}}, checks: map[string][]automerge.Check{"sha1": {red("lint")}}}
		var out strings.Builder
		p := Pass{Notes: n, Reviews: rv, GitHub: trackertest.New(t), Out: &out, Rituals: quotaRituals,
			Quota: quotaMeter(t, agyUsage(0), nil, frac(tt.used))}
		cfg := ghCfg(4, "o/r") // the item has no tier: claude
		if err := p.Run(t.Context(), cfg); err != nil {
			t.Fatal(err)
		}
		if got := dispatched(n); !slices.Equal(got, tt.want) {
			t.Errorf("used %v: dispatches %q, want %q", tt.used, got, tt.want)
		}
		if tt.want == nil && !strings.Contains(out.String(), "not unblocked") {
			t.Errorf("report:\n%s", &out)
		}
	}
}

// No quota, or a harness of a kind that reports none, paces nothing.
func TestQuotaNeutralByDefault(t *testing.T) {
	t.Parallel()
	f := trackertest.New(t)
	f.Add(ready("o/a", 1))
	n := &notes{}
	s := newSink()
	p := Pass{Notes: n, GitHub: f, Out: &strings.Builder{}, Events: s, Rituals: quotaRituals}
	if err := p.Run(t.Context(), ghCfg(9, "o/a")); err != nil {
		t.Fatal(err)
	}
	if got := dispatched(n); len(got) != 1 || len(s.raised) != 0 {
		t.Errorf("dispatches %q, raised %v", got, s.raised)
	}
}
