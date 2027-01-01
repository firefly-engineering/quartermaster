package tools

import (
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
	"github.com/firefly-engineering/quartermaster/worklog/internal/viewmodel"
)

// attention lists what the dashboard's *Waiting on you* does (record.WaitsOnDeveloper), from the
// phase: a summary rewritten since changes neither.
func TestAttentionListsWhatWaitsOnTheDeveloper(t *testing.T) {
	t.Parallel()
	front := map[string]string{
		"refused":  "state: WAITING\nphase: refused\nsummary: reworded\n",
		"old":      "state: WAITING\npublish: refused\nsummary: reworded\n",
		"question": "state: WAITING\nphase: question\nsummary: reworded\n",
		"stalled":  "state: WAITING\nphase: stalled\nsummary: \"stalled: idle\"\n",
		"report":   "state: WAITING\nphase: refused-report\nsummary: \"stalled: report skipped: no\"\n",
		"by-hand":  "state: WAITING\nsummary: on a call\n",
		"exited":   "state: WAITING\nphase: exited\nsummary: \"worker exited: gone\"\n",
		// Not written since before the key: its next write stores the phase.
		"old-exit": "state: WAITING\nsummary: \"worker exited: gone\"\n",
		"awaiting": "state: IN_PROGRESS\nphase: awaiting\n",
	}
	want := map[string]string{
		"refused": "publish refused: reworded", "old": "publish refused: reworded", "question": "question: reworded",
		"stalled": "stalled: idle", "report": "stalled: report skipped: no",
		"exited": "exited: gone",
	}
	recs := map[string]string{}
	for id, fm := range front {
		recs[id] = recordSrc(t, id, fm+"kind: issue\ntitle: "+id+"\n", "", "")
	}
	d := sendDeps(t, recs, newFakeRex(t))
	out, err := d.attention(t.Context(), AttentionInput{})
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, v := range out.Async {
		got[v.Item] = v.Why + ": " + v.Text
	}
	if !maps.Equal(got, want) {
		t.Errorf("attention = %q, want %q", got, want)
	}
}

// The record view and attention show the run's stage.
func TestStageIsShown(t *testing.T) {
	t.Parallel()
	d := sendDeps(t, map[string]string{
		"r-1": recordSrc(t, "r-1", "state: WAITING\nphase: refused\nstage: review\nsummary: no\nkind: issue\ntitle: t\n", "", ""),
	}, newFakeRex(t))
	out, err := d.attention(t.Context(), AttentionInput{})
	if err != nil || len(out.Async) != 1 || out.Async[0].Stage != "review" {
		t.Errorf("attention %+v, %v", out.Async, err)
	}
	if v, err := recordView(d.rec(t, "r-1")); err != nil || v.Stage != "review" {
		t.Errorf("view %+v, %v", v, err)
	}
}

// A sandboxed, unattended record whose pane reports blocked stays out of attention's in_session,
// the dashboard's Waiting on you (WaitsOnDeveloper / blocked: true) and the pulse's OnYou until
// it has been blocked longer than refresh.blocked_after; past it, it appears in all of them.
// Attended and unsandboxed records appear on the first reconcile. A run is sandboxed by its
// harness's key or by its project's environment, all the same.
func TestSandboxedUnattendedBlockedGrace(t *testing.T) {
	t.Parallel()
	t.Run("by the sandbox key", func(t *testing.T) {
		t.Parallel()
		testBlockedGrace(t, func(d *Deps) {
			d.Config.Harness = map[string]config.Harness{"box": {Kind: "claude", Sandbox: config.SandboxPlaypen}, "plain": {Kind: "claude"}}
		})
	})
	t.Run("by the project's environment", func(t *testing.T) {
		t.Parallel()
		testBlockedGrace(t, func(d *Deps) {
			d.Config.Harness = map[string]config.Harness{"box": {Kind: "claude"}, "plain": {Kind: "claude"}}
			inBox(d, "acme")
		})
	})
}

// inBox has owner name an environment of kind playpen, which alone sandboxes its runs.
func inBox(d *Deps, owner string) {
	d.Config.Environment = map[string]config.Environment{"box": {Kind: config.KindPlaypen}}
	d.Config.Projects.Wildcards = map[string]config.Project{owner: {Environment: config.EnvironmentNames{"box"}}}
}

func testBlockedGrace(t *testing.T, sandboxed func(*Deps)) {
	t0 := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	now := t0

	const (
		wsUnattended = "/ws/acme/web/issue-1"
		wsAttended   = "/ws/acme/web/issue-2"
		wsPlain      = "/ws/other/web/issue-3"
	)
	h := newFakeRex(t,
		rexAgent("claude", "web-1", "blocked", wsUnattended, 1),
		rexAgent("claude", "web-2", "blocked", wsAttended, 2),
		rexAgent("claude", "web-3", "blocked", wsPlain, 3),
	)
	recs := map[string]string{
		"boxed-unattended": recordSrc(t, "boxed-unattended",
			"state: IN_PROGRESS\nkind: issue\ntitle: unattended worker\nrepo: acme/web\npane: w1/p1\nws: "+wsUnattended+"\nharness: box\nphase: working\nunattended: true\n", "", ""),
		"boxed-attended": recordSrc(t, "boxed-attended",
			"state: IN_PROGRESS\nkind: issue\ntitle: attended worker\nrepo: acme/web\npane: w1/p2\nws: "+wsAttended+"\nharness: box\nphase: working\n", "", ""),
		"plain-unattended": recordSrc(t, "plain-unattended",
			"state: IN_PROGRESS\nkind: issue\ntitle: unsandboxed worker\nrepo: acme/web\npane: w1/p3\nws: "+wsPlain+"\nharness: plain\nphase: working\nunattended: true\n", "", ""),
	}
	d := sendDeps(t, recs, h)
	sandboxed(&d)
	d.Config.Refresh.BlockedAfter = config.Duration(2 * time.Minute)
	d.StateDir = t.TempDir()
	d.Now = func() time.Time { return now }

	inSessionItems := func() []string {
		t.Helper()
		out, err := d.attention(t.Context(), AttentionInput{})
		if err != nil {
			t.Fatal(err)
		}
		var ids []string
		for _, v := range out.InSession {
			ids = append(ids, v.Item)
		}
		slices.Sort(ids)
		return ids
	}
	untimed := func() []string {
		t.Helper()
		out, err := d.attention(t.Context(), AttentionInput{})
		if err != nil {
			t.Fatal(err)
		}
		var ws []string
		for _, w := range out.Warnings {
			if strings.Contains(w, "no refresh has timed it") {
				ws = append(ws, w)
			}
		}
		return ws
	}

	// Before any refresh at t0: attended and unsandboxed are listed immediately; sandboxed
	// unattended is not, and a warning says no refresh has timed it yet.
	if got, want := inSessionItems(), []string{"boxed-attended", "plain-unattended"}; !slices.Equal(got, want) {
		t.Fatalf("before refresh: in_session = %v, want %v", got, want)
	}
	if ws := untimed(); len(ws) != 1 || !strings.Contains(ws[0], "w1/p1 of boxed-unattended") {
		t.Fatalf("before refresh: untimed warnings = %q", ws)
	}

	// First refresh at t0: attended and unsandboxed become blocked: true; sandboxed unattended
	// stays working (not blocked, not in Waiting on you).
	if _, err := d.refresh(t.Context(), RefreshInput{}); err != nil {
		t.Fatal(err)
	}
	if r := d.rec(t, "boxed-unattended"); r.Blocked || r.WaitsOnDeveloper() {
		t.Fatalf("at t0 after refresh: boxed-unattended waits on developer: %+v", r)
	}
	if r := d.rec(t, "boxed-attended"); !r.Blocked || !r.WaitsOnDeveloper() {
		t.Fatalf("at t0 after refresh: boxed-attended not blocked: %+v", r)
	}
	if r := d.rec(t, "plain-unattended"); !r.Blocked || !r.WaitsOnDeveloper() {
		t.Fatalf("at t0 after refresh: plain-unattended not blocked: %+v", r)
	}
	if got := viewmodel.Count([]*record.Record{d.rec(t, "boxed-unattended")}); got.Running != 1 || got.OnYou != 0 || got.Verdict() != viewmodel.VerdictAFK {
		t.Fatalf("at t0 pulse for boxed-unattended = %+v, verdict %q", got, got.Verdict())
	}

	// At t0 + 1m (less than 2m): still in neither attention nor Waiting on you.
	now = t0.Add(time.Minute)
	if _, err := d.refresh(t.Context(), RefreshInput{}); err != nil {
		t.Fatal(err)
	}
	if got, want := inSessionItems(), []string{"boxed-attended", "plain-unattended"}; !slices.Equal(got, want) {
		t.Fatalf("at t0+1m: in_session = %v, want %v", got, want)
	}
	if r := d.rec(t, "boxed-unattended"); r.Blocked || r.WaitsOnDeveloper() {
		t.Fatalf("at t0+1m: boxed-unattended should still read as working: %+v", r)
	}
	if ws := untimed(); len(ws) != 0 {
		t.Fatalf("at t0+1m: a timed pane is still warned of: %q", ws)
	}

	// At t0 + 2m1s (past 2m): attention lists it even before the next refresh, and refresh sets
	// blocked: true so the dashboard waiting view and pulse list it too.
	now = t0.Add(2*time.Minute + time.Second)
	if got, want := inSessionItems(), []string{"boxed-attended", "boxed-unattended", "plain-unattended"}; !slices.Equal(got, want) {
		t.Fatalf("at t0+2m1s (before refresh): in_session = %v, want %v", got, want)
	}
	if _, err := d.refresh(t.Context(), RefreshInput{}); err != nil {
		t.Fatal(err)
	}
	if r := d.rec(t, "boxed-unattended"); !r.Blocked || !r.WaitsOnDeveloper() {
		t.Fatalf("at t0+2m1s (after refresh): boxed-unattended should be blocked: %+v", r)
	}
	if got := viewmodel.Count([]*record.Record{d.rec(t, "boxed-unattended")}); got.OnYou != 1 || got.Verdict() != viewmodel.VerdictQuick {
		t.Fatalf("at t0+2m1s pulse for boxed-unattended = %+v, verdict %q", got, got.Verdict())
	}
	if got, want := inSessionItems(), []string{"boxed-attended", "boxed-unattended", "plain-unattended"}; !slices.Equal(got, want) {
		t.Fatalf("at t0+2m1s (after refresh): in_session = %v, want %v", got, want)
	}
}

// TestSandboxedUnattendedBlockedNoStateDir: with no state directory no time can be kept, so
// attention lists a sandboxed, unattended record's blocked pane at once.
func TestSandboxedUnattendedBlockedNoStateDir(t *testing.T) {
	t.Parallel()
	const ws = "/ws/acme/web/issue-1"
	h := newFakeRex(t, rexAgent("claude", "web-1", "blocked", ws, 1))
	recs := map[string]string{
		"boxed-unattended": recordSrc(t, "boxed-unattended",
			"state: IN_PROGRESS\nkind: issue\ntitle: unattended worker\nrepo: acme/web\npane: w1/p1\nws: "+ws+"\nharness: box\nphase: working\nunattended: true\n", "", ""),
	}
	d := sendDeps(t, recs, h)
	d.Config.Harness = map[string]config.Harness{"box": {Kind: "claude", Sandbox: config.SandboxPlaypen}}
	d.StateDir = ""
	out, err := d.attention(t.Context(), AttentionInput{})
	if err != nil {
		t.Fatal(err)
	}
	if len(out.InSession) != 1 || out.InSession[0].Item != "boxed-unattended" {
		t.Fatalf("in_session = %+v, want boxed-unattended", out.InSession)
	}
	if len(out.Warnings) != 0 {
		t.Fatalf("warnings = %q", out.Warnings)
	}
}

// attention resolves a ritual's name and scope through Record.RitualName: an unprefixed record of
// kind ritual keeps its own title and gets no configured ritual's scope.
func TestAttentionRitualUsesRitualName(t *testing.T) {
	t.Parallel()
	recs := map[string]string{
		"ritual-login": recordSrc(t, "ritual-login", "state: TODO\nkind: ritual\ntitle: \"login (global): run login\"\nsummary: expired\n", "", ""),
		"login":        recordSrc(t, "login", "state: TODO\nkind: ritual\ntitle: custom login note\nsummary: manual\n", "", ""),
		"ritual-tools": recordSrc(t, "ritual-tools", "state: TODO\nkind: issue\ntitle: issue of ritual-tools\n", "", ""),
	}
	d := sendDeps(t, recs, newFakeRex(t))
	d.Config.Rituals = []config.Ritual{{Name: "login", Scope: "global"}}
	out, err := d.attention(t.Context(), AttentionInput{})
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]AsyncView{}
	for _, v := range out.Async {
		got[v.Item] = v
	}
	want := map[string]AsyncView{
		"ritual-login": {Item: "ritual-login", Title: "login", State: "TODO", Why: "ritual", Text: "expired", Scope: "global"},
		"login":        {Item: "login", Title: "custom login note", State: "TODO", Why: "ritual", Text: "manual"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("async = %+v, want %+v", got, want)
	}
}
