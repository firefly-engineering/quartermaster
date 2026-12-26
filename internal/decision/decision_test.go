package decision_test

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/firefly-engineering/quartermaster/internal/decision"
)

// worth is the decision the tests ask.
func worth() decision.Decision {
	return decision.Decision{
		Name: "worth-it", Question: "Is this worth doing?", Threshold: 0.8,
		Options: []decision.Option{
			{ID: "yes", Description: "It is worth doing."},
			{ID: "no", Description: "It is not worth doing."},
		},
	}
}

// noon is the tests' clock.
func noon() time.Time { return time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC) }

func statePath(t *testing.T) string { return filepath.Join(t.TempDir(), "state", "decisions.json") }

// wantNone fails unless a is no answer for cause, with a reason holding text.
func wantNone(t *testing.T, a decision.Answer, cause decision.Cause, text string) {
	t.Helper()
	if a.OK() || a.Option != "" || a.Probability != 0 || a.Cause != cause || a.Reason == "" || !strings.Contains(a.Reason, text) {
		t.Errorf("answer %+v, want none, cause %q, a reason with %q", a, cause, text)
	}
}

// TestOff answers nothing with no backend, and leaves no state file.
func TestOff(t *testing.T) {
	t.Parallel()
	m := decision.Module{StateFile: statePath(t), Now: noon}
	a := m.Ask(t.Context(), worth(), "text")
	wantNone(t, a, decision.Off, "no backend")
	if a.Backend != "" {
		t.Errorf("backend %q", a.Backend)
	}
	wantNone(t, decision.Module{}.Ask(t.Context(), worth(), "text"), decision.Off, "no backend")
	if m, _ := filepath.Glob(filepath.Dir(m.StateFile) + "*"); len(m) != 0 {
		t.Errorf("files %v", m)
	}
}

// TestBadDecision refuses a decision that cannot be asked before anything is sent.
func TestBadDecision(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		change func(*decision.Decision)
		input  string
		want   string
	}{
		"no name":        {func(d *decision.Decision) { d.Name = "" }, "x", "name"},
		"no question":    {func(d *decision.Decision) { d.Question = " " }, "x", "question"},
		"no threshold":   {func(d *decision.Decision) { d.Threshold = 0 }, "x", "threshold"},
		"high threshold": {func(d *decision.Decision) { d.Threshold = 1.1 }, "x", "threshold"},
		"one option":     {func(d *decision.Decision) { d.Options = d.Options[:1] }, "x", "options"},
		"same option":    {func(d *decision.Decision) { d.Options[1].ID = "yes" }, "x", "twice"},
		"bare option":    {func(d *decision.Decision) { d.Options[1].Description = "" }, "x", "description"},
		"no input":       {func(*decision.Decision) {}, " \n", "input"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newGemini(t, reply("yes", 0.9, 0.1))
			d := worth()
			tc.change(&d)
			wantNone(t, f.ask(t, d, tc.input), decision.Failed, tc.want)
			if n := f.requests.Load(); n != 0 {
				t.Errorf("%d requests", n)
			}
		})
	}
}
