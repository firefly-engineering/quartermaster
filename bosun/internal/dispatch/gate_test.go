package dispatch

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/firefly-engineering/quartermaster/bosun/internal/automerge"
	"github.com/firefly-engineering/quartermaster/bosun/internal/worklog"
	"github.com/firefly-engineering/quartermaster/internal/tracker/trackertest"
)

// oneChannel is a model, named name, with one channel: the harness and the account of the same name.
func oneChannel(name string) worklog.Model {
	return worklog.Model{Name: name, Channels: []worklog.Channel{{Harness: name, Quota: worklog.Quota{Account: name}}}}
}

// ompOnly names the tier ghCfg gives every project, and no other, after omp, the strongest model
// of claude and omp: every other tier, items with none included, may run on either.
var ompOnly = worklog.Rituals{
	Models:      []worklog.Model{oneChannel("claude"), oneChannel("omp")},
	TierMinimum: map[string]string{"default": "claude", tier: "omp"},
}

// claudeOnly names the default tier, items with none included, after claude, the strongest model
// of omp and claude: the tier ghCfg gives every project may run on either.
var claudeOnly = worklog.Rituals{
	Models:      []worklog.Model{oneChannel("omp"), oneChannel("claude")},
	TierMinimum: map[string]string{"default": "claude", tier: "omp"},
}

func withStates(rs worklog.Rituals, states ...worklog.Ritual) worklog.Rituals {
	rs.States = states
	return rs
}

func due(name, scope string) worklog.Ritual {
	return worklog.Ritual{Name: name, Scope: scope, Due: true, Why: "check failed: expired"}
}

func fine(name, scope string) worklog.Ritual { return worklog.Ritual{Name: name, Scope: scope} }

func dispatched(n *notes) []string {
	var got []string
	for _, l := range n.log {
		if strings.HasPrefix(l, "dispatch ") {
			got = append(got, l)
		}
	}
	return got
}

func TestRitualGatesPicks(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		state []worklog.Ritual
		want  []string
		said  []string // what the report names
	}{
		{"no ritual", nil, []string{"dispatch a-1 fresh", "dispatch b-1 fresh"}, nil},
		{"a ritual that is fine", []worklog.Ritual{fine("login", "harness:omp"), fine("vpn", "global")},
			[]string{"dispatch a-1 fresh", "dispatch b-1 fresh"}, nil},
		{"a global ritual holds everything", []worklog.Ritual{due("vpn", "global")}, nil,
			[]string{"vpn", "global"}},
		{"a harness ritual holds the projects whose tier has no other channel", []worklog.Ritual{due("login", "harness:omp")}, nil,
			[]string{"o/a", "o/b", "login", "harness:omp"}},
		{"a harness ritual of another harness holds nothing", []worklog.Ritual{due("login", "harness:claude")},
			[]string{"dispatch a-1 fresh", "dispatch b-1 fresh"}, nil},
		{"a project ritual holds that project", []worklog.Ritual{due("gcloud", "project:o/a")},
			[]string{"dispatch b-1 fresh"}, []string{"o/a", "gcloud", "project:o/a"}},
		{"a ritual of an unopted project holds nothing", []worklog.Ritual{due("gcloud", "project:o/z")},
			[]string{"dispatch a-1 fresh", "dispatch b-1 fresh"}, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := trackertest.New(t)
			f.Add(ready("o/a", 1))
			f.Add(ready("o/b", 1))
			n := &notes{}
			var out strings.Builder
			p := Pass{Notes: n, GitHub: f, Out: &out, Rituals: withStates(ompOnly, tt.state...)}
			if err := p.Run(t.Context(), ghCfg(9, "o/a", "o/b")); err != nil {
				t.Fatal(err)
			}
			if got := dispatched(n); !slices.Equal(got, tt.want) {
				t.Errorf("dispatches %q, want %q", got, tt.want)
			}
			for _, w := range tt.said {
				if !strings.Contains(out.String(), w) {
					t.Errorf("report lacks %q:\n%s", w, &out)
				}
			}
			if tt.said == nil && strings.Contains(out.String(), "held") {
				t.Errorf("report holds something back:\n%s", &out)
			}
		})
	}
}

func TestRitualGatesUnblock(t *testing.T) {
	t.Parallel()
	// The item has no tier, so it routes to claude through default.
	tests := []struct {
		name  string
		state []worklog.Ritual
		want  []string
	}{
		{"no ritual", nil, []string{"dispatch r-5 fresh instruction"}},
		{"a harness ritual of its harness holds the re-prompt", []worklog.Ritual{due("login", "harness:claude")}, nil},
		{"a harness ritual of another harness does not", []worklog.Ritual{due("login", "harness:omp")}, []string{"dispatch r-5 fresh instruction"}},
		{"a project ritual holds it", []worklog.Ritual{due("gcloud", "project:o/r")}, nil},
		{"a global ritual holds it", []worklog.Ritual{due("vpn", "global")}, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			n := &notes{day: worklog.Day{Items: []worklog.Item{inReview("o/r", "r-5", 5)}}}
			rv := &reviews{prs: map[string][]automerge.Open{"o/r": {pr(5, "sha1")}}, checks: map[string][]automerge.Check{"sha1": {red("lint")}}}
			var out strings.Builder
			p := Pass{Notes: n, Reviews: rv, GitHub: trackertest.New(t), Out: &out, Rituals: withStates(claudeOnly, tt.state...)}
			if err := p.Run(t.Context(), ghCfg(4, "o/r")); err != nil {
				t.Fatal(err)
			}
			if got := dispatched(n); !slices.Equal(got, tt.want) {
				t.Errorf("dispatches %q, want %q", got, tt.want)
			}
			if tt.want == nil && !strings.Contains(out.String(), tt.state[0].Name) {
				t.Errorf("report does not name the ritual:\n%s", &out)
			}
		})
	}
}

// TestRitualsUnknownFailsClosed: when the rituals could not be checked, nothing is dispatched and
// the error says why.
func TestRitualsUnknownFailsClosed(t *testing.T) {
	t.Parallel()
	f := trackertest.New(t)
	f.Add(ready("o/r", 1))
	n := &notes{day: worklog.Day{Items: []worklog.Item{inReview("o/r", "r-5", 5)}}}
	rv := &reviews{prs: map[string][]automerge.Open{"o/r": {pr(5, "sha1")}}, checks: map[string][]automerge.Check{"sha1": {red("lint")}}}
	p := Pass{Notes: n, Reviews: rv, GitHub: f, RitualsErr: errors.New("worklog note rituals: exit status 1")}
	err := p.Run(t.Context(), ghCfg(4, "o/r"))
	if err == nil || !strings.Contains(err.Error(), "nothing is dispatched") || !strings.Contains(err.Error(), "worklog note rituals: exit status 1") {
		t.Errorf("err %v", err)
	}
	if len(n.log) != 0 {
		t.Errorf("log %q", n.log)
	}
}

// A harness ritual holds back an issue whose tier label has no channel off that harness, though
// its project's own tier has; an issue with another channel goes.
func TestRitualGatesLabelledTier(t *testing.T) {
	t.Parallel()
	f := trackertest.New(t)
	f.Add(ready("o/a", 1, "tier:refactoring")) // not in tier_minimum: default, claude
	f.Add(ready("o/a", 2, "tier:"+tier))       // omp or claude, as the project's own
	n := &notes{}
	var out strings.Builder
	p := Pass{Notes: n, GitHub: f, Out: &out, Rituals: withStates(claudeOnly, due("login", "harness:claude"))}
	if err := p.Run(t.Context(), ghCfg(9, "o/a")); err != nil {
		t.Fatal(err)
	}
	if got, want := dispatched(n), []string{"dispatch a-2 fresh"}; !slices.Equal(got, want) {
		t.Errorf("dispatches %q, want %q", got, want)
	}
	if !strings.Contains(out.String(), "o/a#1: held back: ritual login") {
		t.Errorf("report lacks the hold:\n%s", &out)
	}
}

// TestRitualPerimeter: a harness ritual holds a fenced project when every channel inside its
// perimeter is on that harness, even when an outside channel is not due, and does not hold a
// project whose perimeter excludes that harness.
func TestRitualPerimeter(t *testing.T) {
	t.Parallel()
	rs := worklog.Rituals{
		States: []worklog.Ritual{due("work-login", "harness:claude-work")},
		Models: []worklog.Model{{Name: "opus", Channels: []worklog.Channel{
			{Harness: "claude", Quota: worklog.Quota{Account: "claude"}},
			{Harness: "claude-work", Quota: worklog.Quota{Account: "work"}},
		}}},
		TierMinimum: map[string]string{"default": "opus"},
	}
	f := trackertest.New(t)
	f.Add(ready("work/app", 1))
	f.Add(ready("me/app", 1))
	cfg := ghCfg(9, "work/app", "me/app")
	w := cfg.Projects["work/app"]
	w.Accounts = []string{"work"}
	cfg.Projects["work/app"] = w
	m := cfg.Projects["me/app"]
	m.Accounts = []string{"claude"}
	cfg.Projects["me/app"] = m

	n := &notes{}
	var out strings.Builder
	p := Pass{Notes: n, GitHub: f, Out: &out, Rituals: rs}
	if err := p.Run(t.Context(), cfg); err != nil {
		t.Fatal(err)
	}
	if got, want := dispatched(n), []string{"dispatch app-1 fresh"}; !slices.Equal(got, want) {
		t.Errorf("dispatches %q, want %q; out:\n%s", got, want, &out)
	}
	if !strings.Contains(out.String(), "work/app: held back: ritual work-login") || !strings.Contains(out.String(), "dispatched ^app-1 in me/app") {
		t.Errorf("report:\n%s", &out)
	}
}
