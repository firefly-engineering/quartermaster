package tools

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/firefly-engineering/quartermaster/internal/rex"
	"github.com/firefly-engineering/quartermaster/internal/rex/rextest"
	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
)

// ritualRexDeps is ritualDeps with a fake rex whose session w1 has focus, and a worklog
// executable for the tab.
func ritualRexDeps(t *testing.T, claudeFails *bool) (Deps, fakeRex) {
	t.Helper()
	d := ritualDeps(t, claudeFails)
	h := newFakeRex(t)
	h.panes(rex.Pane{ID: "w1/p1", Workspace: "w1", Tab: "w1/t1"})
	h.Edit(func(s *rextest.State) { s.Focused = "w1/p1" })
	d.Host.Rex, d.Exe, d.Home = h.Client(), "/bin/worklog", "/home/me"
	return d, h
}

func TestRitualButton(t *testing.T) {
	t.Parallel()
	fails := true
	d, _ := ritualRexDeps(t, &fails)
	if _, err := d.rituals(t.Context(), RitualsInput{}); err != nil {
		t.Fatal(err)
	}
	gcloud, claude := d.recordFile(t, "ritual-gcloud"), d.recordFile(t, "ritual-claude")
	if !strings.Contains(gcloud, "`gcloud auth login`") || !strings.Contains(gcloud, "run: obsidian://shell-commands/?") ||
		!strings.Contains(gcloud, "&execute=abc&_date=2026-10-16&_item=ritual-gcloud") {
		t.Errorf("an argv action has no run URL: %q", gcloud)
	}
	if strings.Contains(claude, "run:") {
		t.Errorf("a sentence action has a run URL: %q", claude)
	}
}

func TestRitualOpen(t *testing.T) {
	t.Parallel()
	d, h := ritualRexDeps(t, new(bool))
	acted := false
	d.Act = func(context.Context, string, []string) error { acted = true; return nil }

	got, err := d.RitualOpen(t.Context(), "2026-10-16", "gcloud")
	if err != nil || got.Name != "gcloud" || got.Pane != "w1/p9" {
		t.Fatalf("RitualOpen = %+v, %v", got, err)
	}
	// One tab, in the focused session, titled with the ritual; it runs the wrapper, which runs the
	// action. Opening runs neither the action nor the check.
	if want := "window run w1 ritual gcloud /home/me /bin/worklog ritual --run --date 2026-10-16 gcloud\n"; h.Writes() != want {
		t.Errorf("writes:\n%s\nwant:\n%s", h.Writes(), want)
	}
	h.ClearCalls()
	d.Config.Flags = config.Flags{Config: "/etc/worklog.toml", Vault: "/repo"}
	if _, err := d.RitualOpen(t.Context(), "2026-10-16", "gcloud"); err != nil {
		t.Fatalf("RitualOpen with flags: %v", err)
	}
	if want := "window run w1 ritual gcloud /home/me /bin/worklog ritual --config /etc/worklog.toml --vault /repo --run --date 2026-10-16 gcloud\n"; h.Writes() != want {
		t.Errorf("writes with flags:\n%s\nwant:\n%s", h.Writes(), want)
	}
	if acted {
		t.Error("RitualOpen ran the action")
	}
	if d.hasRecord("ritual-gcloud") {
		t.Error("RitualOpen wrote a record")
	}

	h.ClearCalls()
	if _, err := d.RitualOpen(t.Context(), "", "claude"); err == nil || !strings.Contains(err.Error(), "sentence") {
		t.Errorf("a sentence action opened: %v", err)
	}
	if _, err := d.RitualOpen(t.Context(), "", "nope"); err == nil || !strings.Contains(err.Error(), "gcloud, claude") {
		t.Errorf("an unknown ritual opened: %v", err)
	}
	if h.Writes() != "" {
		t.Errorf("a refused ritual wrote to rex:\n%s", h.Writes())
	}
}

func TestRitualExec(t *testing.T) {
	t.Parallel()
	passes := false
	d, h := ritualRexDeps(t, new(bool))
	d.Config.Rituals[0].Check = []string{"gcloud", "token"}
	d.Ritual = func(_ context.Context, argv []string) error {
		if passes {
			return nil
		}
		return errCheck
	}
	var ran [][]string
	d.Act = func(_ context.Context, _ string, argv []string) error {
		ran = append(ran, argv)
		passes = true // the developer logged in
		return nil
	}
	if _, err := d.rituals(t.Context(), RitualsInput{}); err != nil {
		t.Fatal(err)
	}
	if r := d.recordFile(t, "ritual-gcloud"); !strings.Contains(r, "state: TODO") {
		t.Fatalf("gcloud is not due:\n%s", r)
	}

	got, err := d.RitualExec(t.Context(), fixtureDate, "gcloud")
	if err != nil || got.ActionErr != nil || got.State.Due {
		t.Fatalf("RitualExec = %+v, %v", got, err)
	}
	if want := [][]string{{"gcloud", "auth", "login"}}; !slices.EqualFunc(ran, want, slices.Equal) {
		t.Errorf("ran %q, want %q", ran, want)
	}
	if r := d.recordFile(t, "ritual-gcloud"); !strings.Contains(r, "state: DONE") || !strings.Contains(r, "summary: 'check passed'") {
		t.Errorf("the record is not DONE:\n%s", r)
	}
	if h.Writes() != "" {
		t.Errorf("RitualExec wrote to rex:\n%s", h.Writes())
	}

	// A sentence action has nothing to run, and an action that fails still gets its check.
	if _, err := d.RitualExec(t.Context(), fixtureDate, "claude"); err == nil {
		t.Error("RitualExec of a sentence action succeeded")
	}
	passes = false
	d.Act = func(context.Context, string, []string) error { return errCheck }
	got, err = d.RitualExec(t.Context(), fixtureDate, "gcloud")
	if err != nil || got.ActionErr == nil || !got.State.Due {
		t.Errorf("RitualExec of a failing action = %+v, %v", got, err)
	}
}

var errCheck = &testError{"check failed"}

type testError struct{ s string }

func (e *testError) Error() string { return e.s }
