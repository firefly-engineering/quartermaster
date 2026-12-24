package quota

import (
	"math"
	"testing"
	"time"
)

func TestSlack(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		windows []Window
		taken   time.Time
		margin  float64
		want    float64
		known   bool
		grace   float64
	}{
		{"no window", nil, now, 0.1, 1.1, true, 0},
		{"half elapsed, a fifth used", []Window{win("5h", 0.2, 150*time.Minute)}, now, 0, 0.3, true, 0},
		{"the margin adds", []Window{win("5h", 0.2, 150*time.Minute)}, now, 0.1, 0.4, true, 0},
		{"over pace is negative", []Window{win("5h", 0.7, 150*time.Minute)}, now, 0, -0.2, true, 0},
		{"no reset time limits nothing", []Window{{Name: "5h", Used: 0.99, Len: 5 * time.Hour}}, now, 0, 1, true, 0},
		{"the worst window", []Window{win("5h", 0.4, 150*time.Minute), win("weekly", 0.5, 6*24*time.Hour)}, now, 0, 1.0/7 - 0.5, true, 0},
		{"a reading from before the reset", []Window{win("5h", 0.9, -time.Minute)}, now.Add(-time.Hour), 0, 0, false, 0},
		{"before the reset, another window over", []Window{win("5h", 0.9, -time.Minute), win("weekly", 0.9, 3*24*time.Hour)}, now.Add(-time.Hour), 0, 4.0/7 - 0.9, true, 0},
		{"before the reset, the other on pace", []Window{win("5h", 0.9, -time.Minute), win("weekly", 0.1, 3*24*time.Hour)}, now.Add(-time.Hour), 0, 0, false, 0},
		{"under the floor, nothing elapsed", []Window{win("5h", 0.01, 5*time.Hour)}, now, 0, 0.04, true, 0.05},
		{"over the floor, nothing elapsed", []Window{win("5h", 0.06, 5*time.Hour)}, now, 0, -0.01, true, 0.05},
		{"past the floor", []Window{win("5h", 0.2, 150*time.Minute)}, now, 0.1, 0.4, true, 0.05},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, known := Slack(tt.windows, tt.taken, now, tt.margin, tt.grace)
			if known != tt.known || (known && math.Abs(got-tt.want) > 1e-9) {
				t.Errorf("Slack = %v, %v; want %v, %v", got, known, tt.want, tt.known)
			}
		})
	}
}

// The slack is negative exactly when Evaluate says over, and unknown exactly when it says unknown.
func TestSlackAgreesWithEvaluate(t *testing.T) {
	t.Parallel()
	for _, used := range []float64{0, 0.01, 0.06, 0.3, 0.5, 0.51, 0.9} {
		for _, margin := range []float64{0, 0.02, 0.1} {
			for _, grace := range []float64{0, DefaultGrace, 0.6} {
				for _, taken := range []time.Time{now, now.Add(-time.Hour)} {
					ws := []Window{win("5h", used, 150*time.Minute), win("weekly", 0.4, -time.Minute)}
					v := Evaluate(ws, taken, now, margin, grace)
					s, known := Slack(ws, taken, now, margin, grace)
					if v.State == Unknown == known || (v.State == Over) != (known && s < 0) {
						t.Errorf("used %v margin %v grace %v taken %v: Evaluate %v, Slack %v %v", used, margin, grace, taken, v.State, s, known)
					}
				}
			}
		}
	}
}

func TestResolve(t *testing.T) {
	t.Parallel()
	claude := Quota{Account: "claude"}
	agyClaude := Quota{Account: "agy", Pool: "Claude and GPT models"}
	agyGemini := Quota{Account: "agy", Pool: "Gemini Models"}
	models := []Model{
		{Name: "gemini", Quotas: []Quota{agyGemini}},
		{Name: "opus", Quotas: []Quota{claude, agyClaude}},
		{Name: "opus-max", Quotas: []Quota{claude}},
	}
	known := func(s float64) Headroom { return Headroom{Slack: s, Known: true} }
	unknown := Headroom{}
	tests := []struct {
		name     string
		minimum  string
		readings map[Quota]Headroom
		model    string
		channel  int
		none     bool
	}{
		{"the weakest model first", "gemini", map[Quota]Headroom{agyGemini: known(0.1), claude: known(0.9)}, "gemini", 0, false},
		{"slack of zero is available", "gemini", map[Quota]Headroom{agyGemini: known(0), claude: known(0.9)}, "gemini", 0, false},
		{"up a rank when the weaker one is over pace", "gemini", map[Quota]Headroom{agyGemini: known(-0.1), claude: known(0.2), agyClaude: known(0.1)}, "opus", 0, false},
		{"the largest slack among channels", "opus", map[Quota]Headroom{claude: known(0.2), agyClaude: known(0.5)}, "opus", 1, false},
		{"a tie goes to the channel listed first", "opus", map[Quota]Headroom{claude: known(0.3), agyClaude: known(0.3)}, "opus", 0, false},
		{"unknown after known", "opus", map[Quota]Headroom{claude: unknown, agyClaude: known(0.01)}, "opus", 1, false},
		{"an unknown channel beats an over-pace one", "opus", map[Quota]Headroom{claude: known(-0.5), agyClaude: unknown}, "opus", 1, false},
		{"unknown alone is available", "opus", map[Quota]Headroom{claude: unknown, agyClaude: unknown}, "opus", 0, false},
		{"a minimum above the weak models skips them", "opus", map[Quota]Headroom{agyGemini: known(0.9), claude: known(0.1), agyClaude: known(0.1)}, "opus", 0, false},
		{"the strongest when the others are over", "opus", map[Quota]Headroom{claude: known(-0.1), agyClaude: known(-0.2)}, "opus", 0, true},
		{"nothing available: the minimum's best", "gemini", map[Quota]Headroom{agyGemini: known(-0.3), claude: known(-0.1), agyClaude: known(-0.2)}, "gemini", 0, true},
		{"nothing available: the largest slack of the minimum", "opus", map[Quota]Headroom{claude: known(-0.3), agyClaude: known(-0.1)}, "opus", 1, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := Resolve(models, tt.minimum, nil, func(q Quota) Headroom { return tt.readings[q] })
			if err != nil {
				t.Fatal(err)
			}
			if models[got.Model].Name != tt.model || got.Channel != tt.channel || got.None != tt.none {
				t.Errorf("Resolve = %s channel %d none=%v; want %s channel %d none=%v",
					models[got.Model].Name, got.Channel, got.None, tt.model, tt.channel, tt.none)
			}
		})
	}
}

func TestResolvePerimeter(t *testing.T) {
	t.Parallel()
	claude := Quota{Account: "claude"}
	agyGemini := Quota{Account: "agy", Pool: "Gemini Models"}
	work := Quota{Account: "work"}
	models := []Model{
		{Name: "gemini", Quotas: []Quota{agyGemini}},
		{Name: "opus", Quotas: []Quota{claude, work}},
	}
	known := func(s float64) Headroom { return Headroom{Slack: s, Known: true} }
	personal := map[string]bool{"claude": true, "agy": true}
	fenced := map[string]bool{"work": true}

	tests := []struct {
		name     string
		minimum  string
		allowed  map[string]bool
		readings map[Quota]Headroom
		model    string
		channel  int
		none     bool
	}{
		{"fenced project skips weaker outside model and uses its own account", "gemini", fenced,
			map[Quota]Headroom{agyGemini: known(0.9), claude: known(0.9), work: known(0.1)}, "opus", 1, false},
		{"fenced project never crosses perimeter even when nothing inside is available", "gemini", fenced,
			map[Quota]Headroom{agyGemini: known(0.9), claude: known(0.9), work: known(-0.5)}, "opus", 1, true},
		{"reserved account is skipped when not in allowed, even with more slack", "opus", personal,
			map[Quota]Headroom{claude: known(0.1), work: known(0.9)}, "opus", 0, false},
		{"reserved account is skipped even when all non-reserved accounts are over pace", "opus", personal,
			map[Quota]Headroom{claude: known(-0.3), work: known(0.9)}, "opus", 0, true},
		{"project naming reserved account uses it", "opus", fenced,
			map[Quota]Headroom{claude: known(0.9), work: known(0.2)}, "opus", 1, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := Resolve(models, tt.minimum, tt.allowed, func(q Quota) Headroom {
				if !tt.allowed[q.Account] {
					t.Errorf("read called for outside account %q", q.Account)
				}
				return tt.readings[q]
			})
			if err != nil {
				t.Fatal(err)
			}
			if models[got.Model].Name != tt.model || got.Channel != tt.channel || got.None != tt.none {
				t.Errorf("Resolve = %s channel %d none=%v; want %s channel %d none=%v",
					models[got.Model].Name, got.Channel, got.None, tt.model, tt.channel, tt.none)
			}
		})
	}
	// Empty non-nil perimeter leaves nothing to run on.
	if _, err := Resolve(models, "gemini", map[string]bool{}, nil); err == nil {
		t.Error("empty perimeter resolved")
	}
	// A perimeter that covers no model at or above minimum fails.
	if _, err := Resolve(models, "opus", map[string]bool{"agy": true}, nil); err == nil {
		t.Error("perimeter with no qualifying channel resolved")
	}
}

// A missing reading of the tests above is Headroom{}: unknown, so available. Not reading what a
// weaker model already settled keeps `agy usage` from running for nothing.
func TestResolveReadsOnlyWhatItNeeds(t *testing.T) {
	t.Parallel()
	a, b := Quota{Account: "a"}, Quota{Account: "b"}
	models := []Model{{Name: "weak", Quotas: []Quota{a}}, {Name: "strong", Quotas: []Quota{b}}}
	var asked []Quota
	if _, err := Resolve(models, "weak", nil, func(q Quota) Headroom {
		asked = append(asked, q)
		return Headroom{Slack: 1, Known: true}
	}); err != nil {
		t.Fatal(err)
	}
	if len(asked) != 1 || asked[0] != a {
		t.Errorf("asked %v, want only %v", asked, a)
	}
}

func TestResolveUnknownMinimum(t *testing.T) {
	t.Parallel()
	if _, err := Resolve([]Model{{Name: "a", Quotas: []Quota{{Account: "x"}}}}, "b", nil, nil); err == nil {
		t.Error("an unknown minimum resolved")
	}
	if _, err := Resolve([]Model{{Name: "a"}}, "a", nil, nil); err == nil {
		t.Error("a model with no channels resolved")
	}
}
