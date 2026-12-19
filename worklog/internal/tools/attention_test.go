package tools

import (
	"bytes"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/firefly-engineering/quartermaster/internal/rex/rextest"
	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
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
		{Project: "acme/web", Item: "t-flaky", Title: "flaky login test", State: "TODO", Why: "triage", Ref: "acme/web#30"},
		{Project: "acme/web", Item: "t-report", Title: "unlabeled report", State: "IN_PROGRESS", Why: "triage", Ref: "acme/web#31"},
		{Project: "acme/web", Item: "key-q", Title: "rotate the key", State: "WAITING", Why: "question", Text: "which vault?", Pane: "w1/p2"},
		{Project: "acme/web", Item: "cache", Title: "port the cache", State: "WAITING", Why: "stuck", Ref: "acme/web#22", Text: "the agent cannot build it", Tier: "design"},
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

// TestAttentionBosun lists an open item of the note-level `## Bosun` section, an event of a
// tick that belongs to no project, and not a settled one.
func TestAttentionBosun(t *testing.T) {
	t.Parallel()
	src := strings.Replace(attentionNote(t), "## 🔄 acme/web",
		"## Bosun\n\n"+
			"- ⬜ bosun holds its GitHub passes, the rate-limit budget is low (core 100/5000 left, resets 15:00 UTC); nothing to do, the first tick after the reset resumes ^bosun-budget\n"+
			"- ✅ an event that has settled is not listed ^bosun-budget-done\n\n"+
			"## 🔄 acme/web", 1)
	d := sendDeps(t, src, newFakeRex(t))
	out, err := d.attention(t.Context(), AttentionInput{})
	if err != nil {
		t.Fatal(err)
	}
	want := AsyncView{
		Item: "bosun-budget", State: "TODO", Why: "event",
		Title: "bosun holds its GitHub passes, the rate-limit budget is low (core 100/5000 left, resets 15:00 UTC); nothing to do, the first tick after the reset resumes",
	}
	if n := len(out.Async); n != 7 || out.Async[n-1] != want {
		t.Errorf("async:\n%+v\nwant the budget event, and only it, last:\n%+v", out.Async, want)
	}
	d.checkNote(t, src)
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
	if len(out.InSession) != 0 || len(out.Async) != 6 {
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

func TestAttentionRituals(t *testing.T) {
	t.Parallel()
	fails := true
	d, _ := ritualRexDeps(t, &fails)
	if _, err := d.rituals(t.Context(), RitualsInput{}); err != nil {
		t.Fatal(err)
	}
	list := func() []AsyncView {
		t.Helper()
		var out bytes.Buffer
		if err := RunVerb(t.Context(), All(d), "attention", nil, &out); err != nil {
			t.Fatal(err)
		}
		var got AttentionOutput
		if err := json.Unmarshal(out.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
		return slices.DeleteFunc(got.Async, func(v AsyncView) bool { return v.Why != "ritual" })
	}
	want := []AsyncView{
		{Item: "ritual-gcloud", Title: "gcloud", State: "TODO", Why: "ritual", Scope: "project:acme/infra", Text: "check failed: ERROR: reauth"},
		{Item: "ritual-claude", Title: "claude", State: "TODO", Why: "ritual", Scope: "harness:claude", Text: "check failed: ERROR: reauth"},
	}
	if got := list(); !slices.Equal(got, want) {
		t.Errorf("async:\n%+v\nwant\n%+v", got, want)
	}

	// A ritual whose check passes is DONE, and no longer waits on anyone.
	fails = false
	if _, err := d.rituals(t.Context(), RitualsInput{}); err != nil {
		t.Fatal(err)
	}
	if got := list(); !slices.Equal(got, want[:1]) {
		t.Errorf("async after claude passed:\n%+v\nwant\n%+v", got, want[:1])
	}

	// The scope comes from the config, not the item's title: a ritual no longer configured
	// still lists, with no scope.
	d.Config.Rituals = slices.DeleteFunc(slices.Clone(d.Config.Rituals), func(r config.Ritual) bool { return r.Name == "gcloud" })
	if got := list(); len(got) != 1 || got[0].Item != "ritual-gcloud" || got[0].Scope != "" {
		t.Errorf("async after gcloud left the config: %+v, want ritual-gcloud with no scope", got)
	}
}

// TestAttentionStalled lists a WAITING item whose summary starts stalled:, with its pane for jump.
func TestAttentionStalled(t *testing.T) {
	t.Parallel()
	src := edited(t, "- Wave 2 after the stack lands.\n",
		"- ⏳ [web#23](https://github.com/acme/web/issues/23): warm the cache — stalled: worker idle in pane w1/p5 <!-- qm pane=w1/p5 ws=/ws/warm --> ^warm\n"+
			"- 🔄 [web#24](https://github.com/acme/web/issues/24): still going — stalled: not a waiting item ^going\n")
	d := sendDeps(t, src, newFakeRex(t))
	var out bytes.Buffer
	if err := RunVerb(t.Context(), All(d), "attention", nil, &out); err != nil {
		t.Fatal(err)
	}
	var got AttentionOutput
	if err := json.Unmarshal(out.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	want := AsyncView{Project: "acme/web", Item: "warm", Title: "warm the cache", State: "WAITING", Why: "stalled", Text: "worker idle in pane w1/p5", Pane: "w1/p5"}
	var stalled []AsyncView
	for _, v := range got.Async {
		if v.Why == "stalled" {
			stalled = append(stalled, v)
		}
	}
	if !slices.Equal(stalled, []AsyncView{want}) {
		t.Errorf("stalled %+v, want only %+v", stalled, want)
	}
}
