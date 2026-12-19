package tools

import (
	"strings"
	"testing"

	"github.com/firefly-engineering/quartermaster/internal/rex/rextest"
)

// attentionNote is the fixture with what waits on the user: the session-store decision, a
// worker asking a question, a waiting item with no question, a stuck one with its tier, a
// settled decision, two items whose markers record panes, and a Triage bucket with an open item,
// a started one and a settled one.
func attentionNote(t *testing.T) string {
	t.Helper()
	src := edited(t,
		"_item=session-store) ^session-store",
		"_item=session-store) <!-- qm pane=w1/p1 --> ^session-store",
		"- Wave 2 after the stack lands.\n",
		"- ⏳ [web#20](https://github.com/acme/web/issues/20): rotate the key — question: which vault? <!-- qm pane=w1/p2 ws=/ws/key --> ^key-q\n"+
			"- ⏳ [web#21](https://github.com/acme/web/issues/21): wait for the vendor — vendor is slow ^vendor\n"+
			"- ⏳ [web#22](https://github.com/acme/web/issues/22): port the cache · Tier: `design` — stuck: the agent cannot build it ^cache\n"+
			"- Wave 2 after the stack lands.\n",
	)
	return strings.Replace(src, yourActions,
		"#### ⬜ Triage\n\n"+
			"- ⬜ [web#30](https://github.com/acme/web/issues/30): flaky login test ^t-flaky\n"+
			"- 🔄 [web#31](https://github.com/acme/web/issues/31): unlabeled report ^t-report\n"+
			"- ✅ [web#32](https://github.com/acme/web/issues/32): triaged already ^t-done\n"+
			"- ❌ [web#33](https://github.com/acme/web/issues/33): dropped ^t-dropped\n\n"+
			yourActions, 1)
}

func TestJump(t *testing.T) {
	t.Parallel()
	h := newFakeRex(t, rexAgent("claude", "web-1", "blocked", "/src/web", 1), rexAgent("claude", "web-2", "idle", "/src/web", 2))
	h.Edit(func(s *rextest.State) { s.Focused = "w1/p2" })
	d := sendDeps(t, attentionNote(t), h)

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
	d := sendDeps(t, attentionNote(t), h)
	for _, c := range []struct{ target, msg string }{
		{"login-stack", `item "login-stack" records no pane`},
		{"no-such", `no work item "no-such"`},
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
