package tools

import (
	"bytes"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/firefly-engineering/quartermaster/internal/rex/rextest"
)

// attentionNote is the fixture with what waits on the user: the session-store decision, a
// worker asking a question, a waiting item with no question, a settled decision, and two items
// whose markers record panes.
func attentionNote(t *testing.T) string {
	t.Helper()
	return edited(t,
		"_item=session-store) ^session-store",
		"_item=session-store) <!-- qm pane=w1/p1 --> ^session-store",
		"- Wave 2 after the stack lands.\n",
		"- ⏳ [web#20](https://github.com/acme/web/issues/20): rotate the key — question: which vault? <!-- qm pane=w1/p2 ws=/ws/key --> ^key-q\n"+
			"- ⏳ [web#21](https://github.com/acme/web/issues/21): wait for the vendor — vendor is slow ^vendor\n"+
			"- Wave 2 after the stack lands.\n",
	)
}

func TestAttention(t *testing.T) {
	t.Parallel()
	h := newFakeRex(t,
		rexAgent("claude", "web-1", "blocked", "/src/web", 1),
		rexAgent("claude", "web-2", "working", "/ws/key", 2),
		rexAgent("omp", "stray", "blocked", "/src/other", 3),
		rexAgent("claude", "web-4", "idle", "/src/web", 4),
	)
	d := sendDeps(t, attentionNote(t), h)

	var out bytes.Buffer
	if err := RunVerb(t.Context(), All(d), "attention", nil, &out); err != nil {
		t.Fatal(err)
	}
	var got AttentionOutput
	if err := json.Unmarshal(out.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	wantIn := []InSessionView{
		{Pane: "w1/p1", Agent: "claude", Name: "web-1", Workspace: "web", Item: "session-store", Project: "acme/web",
			Title: "which session store?"},
		{Pane: "w1/p3", Agent: "omp", Name: "stray", Workspace: "web"},
	}
	if !slices.Equal(got.InSession, wantIn) {
		t.Errorf("in_session:\n%+v\nwant\n%+v", got.InSession, wantIn)
	}
	wantAsync := []AsyncView{
		{Project: "acme/web", Item: "session-store", Title: "which session store?", State: "TODO", Why: "decision", Pane: "w1/p1"},
		{Project: "acme/web", Title: "[web#16](https://github.com/acme/web/issues/16): drop IE11?", State: "TODO", Why: "decision"},
		{Project: "acme/web", Item: "key-q", Title: "rotate the key", State: "WAITING", Why: "question", Text: "which vault?", Pane: "w1/p2"},
	}
	if !slices.Equal(got.Async, wantAsync) {
		t.Errorf("async:\n%+v\nwant\n%+v", got.Async, wantAsync)
	}
	if len(got.Warnings) != 0 {
		t.Errorf("warnings %v", got.Warnings)
	}
	if w := h.Writes(); w != "" {
		t.Errorf("attention wrote to rex:\n%s", w)
	}
	d.checkNote(t, attentionNote(t))
}

// TestAttentionWithoutRex still lists the note's half, and says why the rest is missing.
func TestAttentionWithoutRex(t *testing.T) {
	t.Parallel()
	d := sendDeps(t, attentionNote(t), newFakeRex(t))
	d.Rex = ""
	out, err := d.attention(t.Context(), AttentionInput{})
	if err != nil {
		t.Fatal(err)
	}
	if len(out.InSession) != 0 || len(out.Async) != 3 {
		t.Errorf("out %+v", out)
	}
	if len(out.Warnings) != 1 || !strings.Contains(out.Warnings[0], "rex not found") {
		t.Errorf("warnings %v", out.Warnings)
	}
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
