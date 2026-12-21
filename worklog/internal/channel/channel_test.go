package channel

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/firefly-engineering/quartermaster/internal/quota"
	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
)

var now = time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)

// cfg is the ADR's example: a weak Gemini model on agy's Gemini pool, and opus-high on the claude
// login first and on agy's Claude pool second.
func cfg() config.Config {
	return config.Config{
		Harness: map[string]config.Harness{
			"claude": {Kind: "claude", Args: []string{"--shared"}},
			"agy":    {Kind: "antigravity", Command: "agy"},
		},
		Models: []config.Model{
			{Name: "gemini-carbon", Channels: []config.Channel{{Harness: "agy", Args: []string{"--model", "carbon"}, Pool: "Gemini Models"}}},
			{Name: "opus-high", Channels: []config.Channel{
				{Harness: "claude", Args: []string{"--model", "opus", "--effort", "high"}},
				{Harness: "agy", Args: []string{"--model", "opus-high"}, Pool: "Claude and GPT models"},
			}},
		},
		TierMinimum: map[string]string{"default": "opus-high", "basic-implementation": "gemini-carbon"},
	}
}

// usage is `agy usage --json` with each pool's 5h window used by the fraction given, half through.
func usage(pools map[string]float64) func(context.Context) ([]byte, error) {
	return func(context.Context) ([]byte, error) {
		var groups []string
		for name, used := range pools {
			groups = append(groups, fmt.Sprintf(`{"name":%q,"buckets":[{"window":"5h","remaining_fraction":%v,"reset_time":%q}]}`,
				name, 1-used, now.Add(150*time.Minute).Format(time.RFC3339)))
		}
		return []byte(`{"command":{"data":{"groups":[` + strings.Join(groups, ",") + `]}}}`), nil
	}
}

// claude keeps a status line reading of the claude login: the 5h window used by used, half through.
func claude(t *testing.T, used float64) string {
	t.Helper()
	dir := t.TempDir()
	in := fmt.Sprintf(`{"rate_limits":{"five_hour":{"used_percentage":%v,"resets_at":%d}}}`, used*100, now.Add(150*time.Minute).Unix())
	if err := quota.Record(dir, "claude", []byte(in), now); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestTier(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		tier    string
		claude  float64
		agy     map[string]float64
		prev    Previous
		model   string
		harness string
		args    []string
		none    bool
	}{
		{"the weakest model whose quota has room", "basic-implementation", 0.1, map[string]float64{"Gemini Models": 0.2, "Claude and GPT models": 0},
			Previous{}, "gemini-carbon", "agy", []string{"--model", "carbon"}, false},
		{"up a rank when the weak model is over pace", "basic-implementation", 0.1, map[string]float64{"Gemini Models": 0.9, "Claude and GPT models": 0.4},
			Previous{}, "opus-high", "claude", []string{"--shared", "--model", "opus", "--effort", "high"}, false},
		{"the channel with the largest slack", "design", 0.4, map[string]float64{"Gemini Models": 0, "Claude and GPT models": 0.1},
			Previous{}, "opus-high", "agy", nil, false},
		{"a tier with no minimum of its own uses the default", "", 0.1, map[string]float64{"Gemini Models": 0, "Claude and GPT models": 0.3},
			Previous{}, "opus-high", "claude", nil, false},
		{"nothing available: the minimum's best, flagged", "basic-implementation", 0.9, map[string]float64{"Gemini Models": 0.8, "Claude and GPT models": 0.95},
			Previous{}, "gemini-carbon", "agy", []string{"--model", "carbon"}, true},
		{"a record's channel is reused while it has room", "design", 0.4, map[string]float64{"Claude and GPT models": 0.1},
			Previous{Model: "opus-high", Harness: "claude"}, "opus-high", "claude", nil, false},
		{"a record's channel is left when it is over pace", "design", 0.8, map[string]float64{"Claude and GPT models": 0.1},
			Previous{Model: "opus-high", Harness: "claude"}, "opus-high", "agy", nil, false},
		{"a record's model below the raised minimum is not reused", "design", 0.1, map[string]float64{"Gemini Models": 0, "Claude and GPT models": 0.1},
			Previous{Model: "gemini-carbon", Harness: "agy"}, "opus-high", "claude", nil, false},
		{"a record's model that config dropped resolves again", "design", 0.1, map[string]float64{"Claude and GPT models": 0.1},
			Previous{Model: "gone", Harness: "claude"}, "opus-high", "claude", nil, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			r := Resolver{Config: cfg(), Meter: quota.Meter{Dir: claude(t, tt.claude), Agy: usage(tt.agy), Now: func() time.Time { return now }}}
			got, err := r.Tier(context.Background(), "me/app", tt.tier, tt.prev)
			if err != nil {
				t.Fatal(err)
			}
			if got.Model != tt.model || got.HarnessName != tt.harness || got.None != tt.none {
				t.Fatalf("resolved %s, none=%v; want %s on %s, none=%v", got, got.None, tt.model, tt.harness, tt.none)
			}
			if tt.args != nil {
				if g, w := strings.Join(got.Argv(), " "), strings.Join(tt.args, " "); g != w {
					t.Errorf("argv %q, want %q", g, w)
				}
			}
			if (got.Warning() != "") != tt.none {
				t.Errorf("warning %q with none=%v", got.Warning(), tt.none)
			}
		})
	}
}

// With nothing available the warning names the quota and why it is ahead of pace.
func TestWarningNamesQuotaAndReason(t *testing.T) {
	t.Parallel()
	r := Resolver{Config: cfg(), Meter: quota.Meter{Dir: claude(t, 0.9), Agy: usage(map[string]float64{"Gemini Models": 0.9, "Claude and GPT models": 0.9}), Now: func() time.Time { return now }}}
	got, err := r.Tier(context.Background(), "me/app", "basic-implementation", Previous{})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"antigravity (Gemini Models)", "ahead of pace", "5h window 90% used, 50% elapsed", "gemini-carbon"} {
		if !strings.Contains(got.Warning(), want) {
			t.Errorf("warning %q lacks %q", got.Warning(), want)
		}
	}
}

// A quota nobody reports is unknown, and so available: the first channel listed wins.
func TestZeroMeterIsUnknown(t *testing.T) {
	t.Parallel()
	got, err := Resolver{Config: cfg()}.Tier(context.Background(), "me/app", "design", Previous{})
	if err != nil || got.Model != "opus-high" || got.HarnessName != "claude" || got.None {
		t.Fatalf("resolved %v, %v", got, err)
	}
}

func TestNominal(t *testing.T) {
	t.Parallel()
	r := Resolver{Config: cfg()}
	if got, ok := r.Nominal("me/app", "basic-implementation"); !ok || got.HarnessName != "agy" || got.Model != "gemini-carbon" {
		t.Errorf("Nominal = %v, %v", got, ok)
	}
	if _, ok := (Resolver{}).Nominal("me/app", "design"); ok {
		t.Error("an empty config has a nominal channel")
	}
}

// A channel whose harness config lacks has nothing to start: an error, not an agent with no program.
func TestUndefinedHarness(t *testing.T) {
	t.Parallel()
	c := cfg()
	delete(c.Harness, "claude")
	if _, err := (Resolver{Config: c}).Tier(context.Background(), "me/app", "design", Previous{}); err == nil || !strings.Contains(err.Error(), `"claude"`) {
		t.Errorf("err = %v", err)
	}
}

func TestPerimeter(t *testing.T) {
	t.Parallel()
	c := cfg()
	c.Harness["claude-work"] = config.Harness{Kind: "claude", Account: "work"}
	c.Account = map[string]config.Account{"work": {Reserved: true}}
	c.Models[1].Channels = append(c.Models[1].Channels, config.Channel{Harness: "claude-work"})
	c.Projects = config.Projects{
		Wildcards: map[string]config.Project{"work": {Accounts: []string{"work"}}},
	}

	dir := t.TempDir()
	record := func(acct string, used float64) {
		in := fmt.Sprintf(`{"rate_limits":{"five_hour":{"used_percentage":%v,"resets_at":%d}}}`, used*100, now.Add(150*time.Minute).Unix())
		if err := quota.Record(dir, acct, []byte(in), now); err != nil {
			t.Fatal(err)
		}
	}
	// personal claude and agy are over pace; reserved work has plenty of slack.
	record("claude", 0.9)
	record("work", 0.1)
	m := quota.Meter{Dir: dir, Agy: usage(map[string]float64{"Gemini Models": 0.9, "Claude and GPT models": 0.9}), Now: func() time.Time { return now }}
	r := Resolver{Config: c, Meter: m}

	// An unconfigured project never uses the reserved account, even when all its own are ahead of pace.
	got, err := r.Tier(context.Background(), "me/app", "design", Previous{})
	if err != nil || got.HarnessName != "claude" || !got.None {
		t.Fatalf("personal project = %v (none=%v), err %v; want claude with none=true", got, got.None, err)
	}
	// A project fenced to work uses work, even for a tier whose weakest model is outside the perimeter.
	got, err = r.Tier(context.Background(), "work/app", "basic-implementation", Previous{})
	if err != nil || got.Model != "opus-high" || got.HarnessName != "claude-work" || got.None {
		t.Fatalf("work project = %v (none=%v), err %v; want opus-high on claude-work", got, got.None, err)
	}
	// Previous channel outside the project's perimeter is NOT reused.
	got, err = r.Tier(context.Background(), "work/app", "design", Previous{Model: "opus-high", Harness: "claude"})
	if err != nil || got.HarnessName != "claude-work" {
		t.Fatalf("work project with outside prev = %v, err %v; want claude-work", got, err)
	}
	// Nominal also respects the perimeter.
	if nom, ok := r.Nominal("work/app", "basic-implementation"); !ok || nom.HarnessName != "claude-work" || nom.Model != "opus-high" {
		t.Errorf("Nominal(work/app) = %v, %v; want opus-high on claude-work", nom, ok)
	}
}
