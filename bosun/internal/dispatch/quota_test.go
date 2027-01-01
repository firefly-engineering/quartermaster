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
	"github.com/firefly-engineering/quartermaster/internal/vocab"
)

var quotaNow = time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)

// quotaRituals has two models, weakest first. gemini-carbon runs on agy's Gemini pool. opus-high
// runs on claude's login or on agy's "Claude and GPT models" pool. The project tier (design)
// accepts gemini-carbon and up; every other tier opus-high only.
var quotaRituals = worklog.Rituals{
	Models: []worklog.Model{
		{Name: "gemini-carbon", Channels: []worklog.Channel{{Harness: "agy", Quota: worklog.Quota{Account: "antigravity", Pool: "Gemini Models"}}}},
		{Name: "opus-high", Channels: []worklog.Channel{
			{Harness: "claude", Quota: worklog.Quota{Account: "claude"}},
			{Harness: "agy", Quota: worklog.Quota{Account: "antigravity", Pool: "Claude and GPT models"}},
		}},
	},
	TierMinimum: map[string]string{"default": "opus-high", tier: "gemini-carbon"},
	Harnesses: map[string]worklog.Harness{
		"claude": {Kind: "claude", Account: "claude"},
		"agy":    {Kind: "antigravity", Account: "antigravity"},
	},
}

// agyUsage is `agy usage --json` with the Gemini pool's 5h window used by gemini and the Claude
// and GPT pool's by claudeGPT, each resetting in 2.5h (half elapsed).
func agyUsage(gemini, claudeGPT float64) []byte {
	reset := quotaNow.Add(150 * time.Minute).Format(time.RFC3339)
	return fmt.Appendf(nil, `{"command":{"name":"usage","data":{"groups":[
{"name":"Gemini Models","buckets":[{"id":"g5","window":"5h","remaining_fraction":%g,"reset_time":%q}]},
{"name":"Claude and GPT models","buckets":[{"id":"c5","window":"5h","remaining_fraction":%g,"reset_time":%q}]}]}}}`,
		1-gemini, reset, 1-claudeGPT, reset)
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

// A tier is held only when no channel of a model that qualifies for it has headroom.
func TestQuotaHoldsATierWithNoChannelLeft(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		meter   quota.Meter
		want    []string
		raised  []string // the quota events raised
		cleared []string
		held    []string // what the report names of the hold of the project tier (a), then of the default tier (b)
	}{
		{"weakest model's quota ahead, a stronger channel has headroom: dispatched, not held",
			quotaMeter(t, agyUsage(0.9, 0.1), nil, frac(0.9)),
			[]string{"dispatch a-1 fresh", "dispatch b-1 fresh"}, []string{"quota-antigravity-gemini-models", "quota-claude"},
			[]string{"quota-antigravity-claude-and-gpt-models"}, nil},
		{"claude ahead: the default tier goes through agy's other pool",
			quotaMeter(t, agyUsage(0.1, 0.1), nil, frac(0.8)),
			[]string{"dispatch a-1 fresh", "dispatch b-1 fresh"}, []string{"quota-claude"},
			[]string{"quota-antigravity-gemini-models", "quota-antigravity-claude-and-gpt-models"}, nil},
		{"every channel ahead: both tiers held, each channel named",
			quotaMeter(t, agyUsage(0.9, 0.9), nil, frac(0.9)), nil,
			[]string{"quota-antigravity-claude-and-gpt-models", "quota-antigravity-gemini-models", "quota-claude"}, nil,
			[]string{
				"dispatch: held back for tier design: gemini-carbon on agy (Gemini Models): ahead of pace: 5h window 90% used, 50% elapsed",
				"opus-high on claude (claude): ahead of pace: 5h window 90% used",
				"opus-high on agy (Claude and GPT models): ahead of pace: 5h window 90% used",
				"dispatch: held back for tier default: opus-high on claude (claude)",
			}},
		{"all on pace: both go and the events clear",
			quotaMeter(t, agyUsage(0.5, 0.5), nil, frac(0.5)),
			[]string{"dispatch a-1 fresh", "dispatch b-1 fresh"}, nil,
			[]string{"quota-antigravity-gemini-models", "quota-antigravity-claude-and-gpt-models", "quota-claude"}, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := trackertest.New(t)
			f.Add(ready("o/a", 1)) // tier design: gemini-carbon and up
			f.Add(ready("o/b", 1)) // no tier: opus-high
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
			var raised []string
			for k := range s.raised {
				raised = append(raised, strings.TrimSuffix(k, " "))
			}
			slices.Sort(raised)
			if !slices.Equal(raised, tt.raised) {
				t.Errorf("raised %q, want %q", raised, tt.raised)
			}
			for _, k := range raised {
				if !strings.Contains(s.raised[k+" "], "ahead of pace") {
					t.Errorf("title %q", s.raised[k+" "])
				}
			}
			for _, c := range tt.cleared {
				if !s.cleared[c+" "] {
					t.Errorf("cleared %v, want %q", s.cleared, c)
				}
			}
			if !s.cleared["quota-antigravity "] {
				t.Errorf("the account's event of ADR 0020 is not cleared: %v", s.cleared)
			}
			for _, h := range tt.held {
				if !strings.Contains(out.String(), h) {
					t.Errorf("report lacks %q:\n%s", h, &out)
				}
			}
			if tt.held == nil && strings.Contains(out.String(), "held") {
				t.Errorf("report:\n%s", &out)
			}
			if tt.held != nil && strings.Count(out.String(), "held back for tier") != 2 {
				t.Errorf("each tier's hold is said once:\n%s", &out)
			}
		})
	}
}

// A tier whose weakest model's quota is ahead but whose stronger model has headroom is dispatched,
// and the event of the quota ahead is raised.
func TestQuotaStrongerModelRunsWhenWeakestIsAhead(t *testing.T) {
	t.Parallel()
	f := trackertest.New(t)
	f.Add(ready("o/a", 1))
	n := &notes{}
	s := newSink()
	p := Pass{Notes: n, GitHub: f, Out: &strings.Builder{}, Events: s, Rituals: quotaRituals,
		Quota: quotaMeter(t, agyUsage(0.9, 0), nil, frac(0.9))}
	if err := p.Run(t.Context(), ghCfg(9, "o/a")); err != nil {
		t.Fatal(err)
	}
	if got := dispatched(n); !slices.Equal(got, []string{"dispatch a-1 fresh"}) || s.raised["quota-antigravity-gemini-models "] == "" {
		t.Errorf("dispatches %q, raised %v", got, s.raised)
	}
}

// Usage that cannot be read holds nothing, says so once per quota, and leaves the events as they are.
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
	for _, q := range []string{"quota of claude unknown", "quota of antigravity (Gemini Models) unknown", "quota of antigravity (Claude and GPT models) unknown"} {
		if got := strings.Count(out.String(), q); got != 1 {
			t.Errorf("%q said %d times:\n%s", q, got, &out)
		}
	}
	for k := range s.raised {
		if strings.HasPrefix(k, "quota-") {
			t.Errorf("raised %v", s.raised)
		}
	}
	for k := range s.cleared {
		if strings.HasPrefix(k, "quota-") && k != "quota-antigravity " { // the account's event of ADR 0020 clears whatever the readings
			t.Errorf("cleared %v: usage unknown changes no event", s.cleared)
		}
	}
}

// An unblock is held like a pick, and nothing running is stopped.
func TestQuotaHoldsUnblock(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		claude, cg float64
		want       []string
	}{{0.9, 0.9, nil}, {0.9, 0.1, []string{"dispatch r-5 fresh instruction"}}, {0.1, 0.9, []string{"dispatch r-5 fresh instruction"}}} {
		n := &notes{day: worklog.Day{Items: []worklog.Item{inReview("o/r", "r-5", 5)}}}
		rv := &reviews{prs: map[string][]automerge.Open{"o/r": {pr(5, "sha1")}}, checks: map[string][]automerge.Check{"sha1": {red("lint")}}}
		var out strings.Builder
		p := Pass{Notes: n, Reviews: rv, GitHub: trackertest.New(t), Out: &out, Rituals: quotaRituals,
			Quota: quotaMeter(t, agyUsage(0, tt.cg), nil, frac(tt.claude))}
		cfg := ghCfg(4, "o/r") // the item has no tier: opus-high
		if err := p.Run(t.Context(), cfg); err != nil {
			t.Fatal(err)
		}
		if got := dispatched(n); !slices.Equal(got, tt.want) {
			t.Errorf("claude %v, pool %v: dispatches %q, want %q", tt.claude, tt.cg, got, tt.want)
		}
		if tt.want == nil && !strings.Contains(out.String(), "not unblocked") {
			t.Errorf("report:\n%s", &out)
		}
	}
}

// A due ritual of a harness takes its channels out of the choice: the tier still goes through the
// other channel, and is held when none is left.
func TestQuotaPassesOverADueHarness(t *testing.T) {
	t.Parallel()
	rs := quotaRituals
	rs.States = []worklog.Ritual{due("login", "harness:agy")}
	f := trackertest.New(t)
	f.Add(ready("o/b", 1))
	n := &notes{}
	cfg := ghCfg(9, "o/b")
	b := cfg.Projects["o/b"]
	b.Dispatch.Tier = ""
	cfg.Projects["o/b"] = b
	// claude is ahead and agy's pool is not: its one other channel is on the harness whose ritual is due.
	p := Pass{Notes: n, GitHub: f, Out: &strings.Builder{}, Rituals: rs, Quota: quotaMeter(t, agyUsage(0, 0), nil, frac(0.9))}
	if err := p.Run(t.Context(), cfg); err != nil {
		t.Fatal(err)
	}
	if got := dispatched(n); got != nil {
		t.Errorf("dispatches %q, want none", got)
	}
}

// No quota paces nothing.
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

// TestQuotaPerimeter: a fenced project is held when its own channels are over pace even though an
// outside channel is on pace, and an unfenced project does not fall back onto a reserved account.
func TestQuotaPerimeter(t *testing.T) {
	t.Parallel()
	rs := worklog.Rituals{
		Models: []worklog.Model{
			{Name: "gemini-carbon", Channels: []worklog.Channel{
				{Harness: "agy", Quota: worklog.Quota{Account: "antigravity", Pool: "Gemini Models"}},
			}},
			{Name: "opus-high", Channels: []worklog.Channel{
				{Harness: "claude", Quota: worklog.Quota{Account: "claude"}},
				{Harness: "claude-work", Quota: worklog.Quota{Account: "work"}},
			}},
		},
		TierMinimum: map[string]string{"default": "opus-high", tier: "gemini-carbon"},
		Harnesses: map[string]worklog.Harness{
			"claude":      {Kind: "claude", Account: "claude"},
			"claude-work": {Kind: "claude", Account: "work"},
			"agy":         {Kind: "antigravity", Account: "antigravity"},
		},
	}
	meter := func(t *testing.T, claudeUsed, workUsed, agyGeminiUsed float64) quota.Meter {
		t.Helper()
		dir := t.TempDir()
		rec := func(acct string, used float64) {
			in := fmt.Sprintf(`{"rate_limits":{"five_hour":{"used_percentage":%g,"resets_at":%d}}}`, used*100, quotaNow.Add(150*time.Minute).Unix())
			if err := quota.Record(dir, acct, []byte(in), quotaNow); err != nil {
				t.Fatal(err)
			}
		}
		rec("claude", claudeUsed)
		rec("work", workUsed)
		return quota.Meter{Dir: dir, Now: func() time.Time { return quotaNow },
			Agy: func(context.Context) ([]byte, error) { return agyUsage(agyGeminiUsed, 0), nil }}
	}

	t.Run("fenced project held when its own channel is over pace despite outside channel on pace", func(t *testing.T) {
		t.Parallel()
		f := trackertest.New(t)
		f.Add(ready("work/app", 1))
		f.Add(ready("me/app", 1))
		cfg := ghCfg(9, "work/app", "me/app")
		w := cfg.Projects["work/app"]
		w.Accounts = []string{"work"}
		cfg.Projects["work/app"] = w
		m := cfg.Projects["me/app"]
		m.Accounts = []string{"antigravity", "claude"}
		cfg.Projects["me/app"] = m

		n := &notes{}
		var out strings.Builder
		// work is over pace (0.9); claude and agy are on pace (0.1).
		p := Pass{Notes: n, GitHub: f, Out: &out, Rituals: rs, Quota: meter(t, 0.1, 0.9, 0.1)}
		if err := p.Run(t.Context(), cfg); err != nil {
			t.Fatal(err)
		}
		if got, want := dispatched(n), []string{"dispatch app-1 fresh"}; !slices.Equal(got, want) {
			t.Errorf("dispatches %q, want only me/app (%q); out:\n%s", got, want, &out)
		}
		if !strings.Contains(out.String(), "work/app#1: held back:") || !strings.Contains(out.String(), "claude-work (work)") {
			t.Errorf("report lacks work/app hold on work:\n%s", &out)
		}
		if strings.Contains(out.String(), "opus-high on claude (claude)") {
			t.Errorf("work/app hold mentioned outside channel claude:\n%s", &out)
		}
	})

	t.Run("unfenced project held when non-reserved accounts are over pace despite reserved account on pace", func(t *testing.T) {
		t.Parallel()
		f := trackertest.New(t)
		f.Add(ready("work/app", 1))
		f.Add(ready("me/app", 1))
		cfg := ghCfg(9, "work/app", "me/app")
		w := cfg.Projects["work/app"]
		w.Accounts = []string{"work"}
		cfg.Projects["work/app"] = w
		m := cfg.Projects["me/app"]
		m.Accounts = []string{"antigravity", "claude"}
		cfg.Projects["me/app"] = m

		n := &notes{}
		var out strings.Builder
		// claude and agy are over pace (0.9); reserved work is on pace (0.1).
		p := Pass{Notes: n, GitHub: f, Out: &out, Rituals: rs, Quota: meter(t, 0.9, 0.1, 0.9)}
		if err := p.Run(t.Context(), cfg); err != nil {
			t.Fatal(err)
		}
		if got, want := dispatched(n), []string{"dispatch app-1 fresh"}; !slices.Equal(got, want) {
			t.Errorf("dispatches %q, want only work/app (%q); out:\n%s", got, want, &out)
		}
		if !strings.Contains(out.String(), "me/app#1: held back:") || !strings.Contains(out.String(), "dispatched ^app-1 in work/app") {
			t.Errorf("report:\n%s", &out)
		}
	})

	t.Run("unblock respects project perimeter", func(t *testing.T) {
		t.Parallel()
		n := &notes{day: worklog.Day{Items: []worklog.Item{inReview("work/app", "app-5", 5)}}}
		rv := &reviews{prs: map[string][]automerge.Open{"work/app": {pr(5, "sha1")}}, checks: map[string][]automerge.Check{"sha1": {red("lint")}}}
		cfg := ghCfg(4, "work/app")
		w := cfg.Projects["work/app"]
		w.Accounts = []string{"work"}
		cfg.Projects["work/app"] = w
		var out strings.Builder
		p := Pass{Notes: n, Reviews: rv, GitHub: trackertest.New(t), Out: &out, Rituals: rs, Quota: meter(t, 0.1, 0.9, 0.1)}
		if err := p.Run(t.Context(), cfg); err != nil {
			t.Fatal(err)
		}
		if got := dispatched(n); got != nil {
			t.Errorf("dispatches %q, want none", got)
		}
		if !strings.Contains(out.String(), "not unblocked") || !strings.Contains(out.String(), "claude-work") {
			t.Errorf("report:\n%s", &out)
		}
	})
}

// An unblock is held by the preflight of the channel the record last ran on, which a dispatch
// again reuses, and not by that of the channel a new pick would take.
func TestPreflightHoldsTheResolvedHarness(t *testing.T) {
	t.Parallel()
	r := &run{Pass: Pass{Rituals: quotaRituals, Preflight: map[string][]string{"agy": {"harness agy: x"}}}}
	for _, tt := range []struct {
		tier, model, harness string
		held                 bool
	}{
		{tier: tier, held: true},                         // gemini-carbon, on agy
		{tier: "", held: false},                          // opus-high, claude listed first
		{model: "opus-high", harness: "agy", held: true}, // it ran on agy
	} {
		if got := r.preflightHolds("o/r", tt.tier, vocab.Marker{Model: tt.model, Harness: tt.harness}); got != tt.held {
			t.Errorf("%+v: held %v", tt, got)
		}
	}
}

// A record decoded from the worklog's JSON carries the harness it last ran on, so a preflight that
// fails for that harness holds the unblock, though a new pick would run on another. That the
// worklog writes this shape is for the client's TestRealWorklog to say.
func TestPreflightHoldsTheHarnessARecordRanOn(t *testing.T) {
	t.Parallel()
	for harness, want := range map[string][]string{"agy": nil, "claude": {"dispatch r-5 fresh instruction"}} {
		t.Run(harness, func(t *testing.T) {
			t.Parallel()
			read := func(context.Context, ...string) ([]byte, error) {
				return fmt.Appendf(nil, `{"note":null,"records":[{"id":"r-5","kind":"issue","state":"IN_REVIEW","repo":"o/r","ref":"o/r#5",
"dispatch":{"pane":"s/r-5","ws":"/w/o/r/issue-5","model":"opus-high","harness":%q}}]}`, harness), nil
			}
			day, err := worklog.New(read, "").Day(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			n := &notes{day: day}
			rv := &reviews{prs: map[string][]automerge.Open{"o/r": {pr(5, "sha1")}}, checks: map[string][]automerge.Check{"sha1": {red("lint")}}}
			var out strings.Builder
			p := Pass{Notes: n, Reviews: rv, GitHub: trackertest.New(t), Out: &out, Rituals: quotaRituals,
				Preflight: map[string][]string{"agy": {"harness agy: x"}}}
			if err := p.Run(t.Context(), ghCfg(4, "o/r")); err != nil {
				t.Fatal(err)
			}
			if got := dispatched(n); !slices.Equal(got, want) {
				t.Errorf("dispatches %q, want %q; out:\n%s", got, want, &out)
			}
			if held := strings.Contains(out.String(), "held back work for harness agy"); held != (want == nil) {
				t.Errorf("said held: %v; out:\n%s", held, &out)
			}
		})
	}
}
