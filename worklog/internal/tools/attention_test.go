package tools

import (
	"strings"
	"testing"

	"github.com/firefly-engineering/quartermaster/internal/rex/rextest"
	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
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

	if out, err := d.Jump(t.Context(), "", "session-store", false); err != nil || out != (JumpOutput{Pane: "w1/p1", Item: "session-store"}) {
		t.Errorf("jump to an item = %+v, %v", out, err)
	}
	if out, err := d.Jump(t.Context(), "", "w1/p2", false); err != nil || out != (JumpOutput{Pane: "w1/p2"}) {
		t.Errorf("jump to a pane = %+v, %v", out, err)
	}
	if out, err := d.Jump(t.Context(), "", "", true); err != nil || out.Pane != "w1/p1" {
		t.Errorf("jump back = %+v, %v", out, err)
	}
	if want := "focus w1/p1\nfocus w1/p2\nfocus-back\n"; h.Writes() != want {
		t.Errorf("rex got\n%s\nwant\n%s", h.Writes(), want)
	}
	if _, err := d.Jump(t.Context(), "", "", true); err != nil {
		t.Errorf("jump back again: %v", err)
	}
	if _, err := d.Jump(t.Context(), "", "", true); err == nil || !strings.Contains(err.Error(), "no earlier focus") {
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
		if _, err := d.Jump(t.Context(), "", c.target, false); err == nil || !strings.Contains(err.Error(), c.msg) {
			t.Errorf("jump %q: %v, want %q", c.target, err, c.msg)
		}
	}
	if _, err := d.Jump(t.Context(), "", "x", true); err == nil {
		t.Error("jump --back with a target succeeded")
	}
	if w := h.Writes(); strings.Contains(w, "focus w1/p1") {
		t.Errorf("a refused jump focused:\n%s", w)
	}
}

// A record whose pane is on another machine names no pane of this rex: jump refuses it, and an agent
// blocked in a pane of the same id here is listed as nobody's.
func TestPaneOnAnotherMachine(t *testing.T) {
	t.Parallel()
	h := newFakeRex(t, rexAgent("claude", "web-1", "blocked", "/src/web", 1))
	d := sendDeps(t, map[string]string{
		"session-store": sessionStore(t, "pane: w1/p1\nws: /work/o/r/session-store\nmachine: shirka\npane_machine: shirka\n", "web"),
	}, h)
	d.Config.Machine = map[string]config.Machine{"shirka": {Rex: "shirka", WorkspaceRoot: "/work"}}
	if _, err := d.Jump(t.Context(), "", "session-store", false); err == nil || !strings.Contains(err.Error(), "is on machine shirka") {
		t.Errorf("jump: %v", err)
	}
	if w := h.Writes(); w != "" {
		t.Errorf("rex got %q", w)
	}
	out, err := d.attention(t.Context(), AttentionInput{})
	if err != nil || len(out.InSession) != 1 || out.InSession[0].Item != "" {
		t.Errorf("attention %+v, %v", out, err)
	}
}
