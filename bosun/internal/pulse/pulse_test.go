package pulse

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/firefly-engineering/quartermaster/bosun/internal/worklog"
	"github.com/firefly-engineering/quartermaster/internal/quota"
)

type fakeNotes struct {
	rituals    worklog.Rituals
	ritualsErr error
	pulseErr   error
	got        []worklog.Pulse
}

func (f *fakeNotes) Rituals(context.Context) (worklog.Rituals, error) { return f.rituals, f.ritualsErr }
func (f *fakeNotes) Pulse(_ context.Context, p worklog.Pulse) (worklog.PulseResult, error) {
	f.got = append(f.got, p)
	return worklog.PulseResult{}, f.pulseErr
}

type fakeBudgets map[string]quota.Budget

func (f fakeBudgets) Budget(_ context.Context, a quota.Account) quota.Budget {
	return f[a.Name+"/"+a.Pool]
}

var reset = time.Date(2026, 12, 20, 14, 0, 0, 0, time.UTC)

func TestRunSendsTheCapAndEachAccountOnce(t *testing.T) {
	t.Parallel()
	n := &fakeNotes{rituals: worklog.Rituals{Harnesses: map[string]worklog.Harness{
		"claude":   {Kind: "claude", Account: "work"},
		"claude-2": {Kind: "claude", Account: "work"}, // the same account: one budget
		"agy":      {Kind: "antigravity", Account: "gem", Pool: "Gemini Models"},
		"omp":      {Kind: "omp", Account: "other"}, // not paced
	}}}
	b := fakeBudgets{
		"work/":             {Verdict: quota.Verdict{State: quota.OnPace}, Windows: []quota.Use{{Name: "5h", Used: 0.4, Elapsed: 0.5, Reset: reset}}},
		"gem/Gemini Models": {Verdict: quota.Verdict{State: quota.Over, Why: "5h window"}, Windows: []quota.Use{{Name: "5h", Used: 0.9, Elapsed: 0.1, Reset: reset}}},
	}
	var out bytes.Buffer
	if err := (Pass{Notes: n, Budgets: b, Cap: 3, Out: &out}).Run(t.Context()); err != nil {
		t.Fatal(err)
	}
	if len(n.got) != 1 {
		t.Fatalf("%d pulses, want 1", len(n.got))
	}
	p := n.got[0]
	if p.Cap != 3 || len(p.Budgets) != 2 {
		t.Fatalf("pulse %+v", p)
	}
	if g := p.Budgets[0]; g.Account != "gem" || g.Pool != "Gemini Models" || !g.Over || g.Unknown != "" || len(g.Windows) != 1 {
		t.Errorf("gem %+v", g)
	}
	if w := p.Budgets[1]; w.Account != "work" || w.Over || w.Windows[0] != (worklog.Window{Name: "5h", Used: 0.4, Elapsed: 0.5, Reset: reset}) {
		t.Errorf("work %+v", w)
	}
}

func TestRunSaysUnknownForAnUnreadableAccount(t *testing.T) {
	t.Parallel()
	n := &fakeNotes{rituals: worklog.Rituals{Harnesses: map[string]worklog.Harness{"claude": {Kind: "claude", Account: "work"}}}}
	b := fakeBudgets{"work/": {Verdict: quota.Verdict{State: quota.Unknown, Why: "no reading kept"}}}
	if err := (Pass{Notes: n, Budgets: b, Out: &bytes.Buffer{}}).Run(t.Context()); err != nil {
		t.Fatal(err)
	}
	if g := n.got[0].Budgets[0]; g.Unknown != "no reading kept" || g.Over || len(g.Windows) != 0 {
		t.Errorf("budget %+v", g)
	}
}

// Without the harnesses the pulse still goes, with no budgets, and says why on the output.
func TestRunWritesThePulseWhenTheHarnessesAreUnknown(t *testing.T) {
	t.Parallel()
	n := &fakeNotes{ritualsErr: errors.New("boom")}
	var out bytes.Buffer
	if err := (Pass{Notes: n, Budgets: fakeBudgets{}, Cap: 2, Out: &out}).Run(t.Context()); err != nil {
		t.Fatal(err)
	}
	if len(n.got) != 1 || n.got[0].Cap != 2 || len(n.got[0].Budgets) != 0 || !strings.Contains(out.String(), "boom") {
		t.Errorf("got %+v, out %q", n.got, out.String())
	}
}

func TestRunReturnsTheWorklogsFailure(t *testing.T) {
	t.Parallel()
	n := &fakeNotes{pulseErr: errors.New("no vault")}
	if err := (Pass{Notes: n, Out: &bytes.Buffer{}}).Run(t.Context()); err == nil || !strings.Contains(err.Error(), "no vault") {
		t.Errorf("err = %v", err)
	}
}
