package tools

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/firefly-engineering/quartermaster/internal/rex"
	"github.com/firefly-engineering/quartermaster/internal/rex/rextest"
	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/machine"
	"github.com/firefly-engineering/quartermaster/worklog/internal/machine/machinetest"
)

// jumpRecords are two records: session-store, whose pane is recorded, and login-stack, whose is not.
func jumpRecords(t *testing.T) map[string]string {
	t.Helper()
	return map[string]string{
		"session-store": sessionStore(t, "pane: w1/p1\n", "web"),
		"login-stack":   recordSrc(t, "login-stack", "state: IN_REVIEW\nkind: issue\ntitle: the login stack\nsummary: up\n", "", ""),
	}
}

func TestJump(t *testing.T) {
	t.Parallel()
	h := newFakeRex(t, rexAgent("claude", "web-1", "blocked", "/src/web", 1), rexAgent("claude", "web-2", "idle", "/src/web", 2))
	h.Edit(func(s *rextest.State) { s.Focused = "w1/p2" })
	d := sendDeps(t, jumpRecords(t), h)

	if out, err := d.Jump(t.Context(), "", "", "session-store", false); err != nil || out != (JumpOutput{Pane: "w1/p1", Item: "session-store"}) {
		t.Errorf("jump to an item = %+v, %v", out, err)
	}
	if out, err := d.Jump(t.Context(), "", "", "w1/p2", false); err != nil || out != (JumpOutput{Pane: "w1/p2"}) {
		t.Errorf("jump to a pane = %+v, %v", out, err)
	}
	if out, err := d.Jump(t.Context(), "", "", "", true); err != nil || out.Pane != "w1/p1" {
		t.Errorf("jump back = %+v, %v", out, err)
	}
	if want := "focus w1/p1\nfocus w1/p2\nfocus-back\n"; h.Writes() != want {
		t.Errorf("rex got\n%s\nwant\n%s", h.Writes(), want)
	}
	if _, err := d.Jump(t.Context(), "", "", "", true); err != nil {
		t.Errorf("jump back again: %v", err)
	}
	if _, err := d.Jump(t.Context(), "", "", "", true); err == nil || !strings.Contains(err.Error(), "no earlier focus") {
		t.Errorf("jump back with no history: %v", err)
	}
}

func TestJumpRefuses(t *testing.T) {
	t.Parallel()
	h := newFakeRex(t, rexAgent("claude", "web-1", "blocked", "/src/web", 1))
	d := sendDeps(t, jumpRecords(t), h)
	for _, c := range []struct{ target, msg string }{
		{"login-stack", `record "login-stack" records no pane`},
		{"no-such", `no record "no-such"`},
		{"w1/p9", "pane w1/p9 is gone"},
		{"Bad Id", "neither a pane id"},
	} {
		if _, err := d.Jump(t.Context(), "", "", c.target, false); err == nil || !strings.Contains(err.Error(), c.msg) {
			t.Errorf("jump %q: %v, want %q", c.target, err, c.msg)
		}
	}
	if _, err := d.Jump(t.Context(), "", "", "x", true); err == nil {
		t.Error("jump --back with a target succeeded")
	}
	if w := h.Writes(); strings.Contains(w, "focus w1/p1") {
		t.Errorf("a refused jump focused:\n%s", w)
	}
}

// Each machine's panes are its own: jump focuses a record's on its machine, attention names the machine and
// the record of each blocked one, and neither takes this machine's pane of the same id for it.
func TestPaneOnAnotherMachine(t *testing.T) {
	t.Parallel()
	h := newFakeRex(t, rexAgent("claude", "web-1", "blocked", "/src/web", 1))
	there := newFakeRex(t, rexAgent("claude", "web-9", "blocked", "/work/web", 1))
	d := sendDeps(t, map[string]string{
		"session-store": sessionStore(t, "pane: w1/p1\nws: /work/o/r/session-store\nmachine: shirka\npane_machine: shirka\nblocked: true\n", "web"),
	}, h)
	d.Config.Machine = map[string]config.Machine{"shirka": {Rex: "shirka", WorkspaceRoot: "/work"}}
	m := machinetest.New(nil)
	m.Client = there.Client()
	d.Machines = map[string]machine.Machine{"shirka": m}

	out, err := d.attention(t.Context(), AttentionInput{})
	if err != nil || len(out.InSession) != 2 || out.InSession[0].Item != "" || out.InSession[0].PaneMachine != "" ||
		out.InSession[1].Item != "session-store" || out.InSession[1].PaneMachine != "shirka" {
		t.Errorf("attention %+v, %v", out, err)
	}
	for _, c := range [][2]string{{"", "session-store"}, {"shirka", "w1/p1"}} {
		got, err := d.Jump(t.Context(), "", c[0], c[1], false)
		if err != nil || got.Pane != "w1/p1" || got.Machine != "shirka" || got.Unfocused != "" || !strings.Contains(got.String(), "in session w1 on machine shirka") {
			t.Errorf("jump %q: %+v, %v", c, got, err)
		}
	}
	if h.Writes() != "" || there.Writes() != "focus w1/p1\nfocus w1/p1\n" {
		t.Errorf("here %q, there %q", h.Writes(), there.Writes())
	}
	if _, err := d.Jump(t.Context(), "", "shirka", "w1/p9", false); err == nil || !strings.Contains(err.Error(), "gone from machine shirka") {
		t.Errorf("a pane that is gone there: %v", err)
	}
	for _, c := range [][2]string{{"none", "w1/p1"}, {"shirka", "session-store"}} {
		if got, err := d.Jump(t.Context(), "", c[0], c[1], false); err == nil {
			t.Errorf("jump %q: %+v", c, got)
		}
	}

	m.Client = rex.Client{Run: func(context.Context, ...string) ([]byte, error) { return nil, errors.New("no route") }}
	got, err := d.Jump(t.Context(), "", "", "session-store", false)
	if err != nil || !strings.Contains(got.String(), "it is in session w1 on machine shirka, which could not be asked to focus it: ") || !strings.Contains(got.Unfocused, "no route") {
		t.Errorf("a machine that does not answer: %+v, %v", got, err)
	}
	out, err = d.attention(t.Context(), AttentionInput{})
	if err != nil || len(out.InSession) != 1 || len(out.Warnings) != 1 || !strings.Contains(out.Warnings[0], "of machine shirka are missing") ||
		len(out.Async) != 1 || out.Async[0].Why != "blocked" || out.Async[0].PaneMachine != "shirka" {
		t.Errorf("attention with it silent %+v, %v", out, err)
	}
}
