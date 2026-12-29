package refresh

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/firefly-engineering/quartermaster/internal/rex"
	"github.com/firefly-engineering/quartermaster/internal/rex/rextest"
	"github.com/firefly-engineering/quartermaster/internal/tracker"
	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/environment"
	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
	"github.com/firefly-engineering/quartermaster/worklog/internal/run"
)

// TestKeptTabs reports DONE or DROPPED records whose tabs refresh could not close because their
// agents are working or blocked once that has lasted longer than the configured time, and closes
// an idle agent's tab as usual (spec §9.2).
func TestKeptTabs(t *testing.T) {
	t.Parallel()
	const (
		wsDone    = "/ws/acme/web/issue-1"
		wsDrop    = "/ws/acme/web/issue-2"
		wsIdle    = "/ws/acme/web/issue-3"
		wsReview  = "/ws/acme/web/issue-4"
		wsRenamed = "/ws/acme/web/issue-5"
	)
	t0 := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	now := t0
	dir := t.TempDir()

	rx := rextest.New(t)
	rx.Edit(func(s *rextest.State) {
		s.Workspace("w1", "web")
		s.Agent(rex.Agent{Kind: "claude", Name: "web-1", Workspace: "w1", Tab: "w1/t1", Pane: "w1/p1", Cwd: wsDone, Status: rex.Working})
		s.Agent(rex.Agent{Kind: "claude", Name: "web-2", Workspace: "w1", Tab: "w1/t2", Pane: "w1/p2", Cwd: wsDrop, Status: rex.Blocked})
		s.Agent(rex.Agent{Kind: "claude", Name: "web-3", Workspace: "w1", Tab: "w1/t3", Pane: "w1/p3", Cwd: wsIdle, Status: rex.Idle})
		s.Agent(rex.Agent{Kind: "claude", Name: "web-4", Workspace: "w1", Tab: "w1/t4", Pane: "w1/p4", Cwd: wsReview, Status: rex.Working})
		s.Agent(rex.Agent{Kind: "claude", Name: "mine", Workspace: "w1", Tab: "w1/t5", Pane: "w1/p5", Cwd: wsRenamed, Status: rex.Working})
	})
	setStatus := func(blockID, status string) {
		rx.Edit(func(s *rextest.State) {
			for i := range s.Sessions[0].Blocks {
				if s.Sessions[0].Blocks[i].ID == blockID {
					s.Sessions[0].Blocks[i].Status = status
				}
			}
		})
	}

	gitOK := func(context.Context, ...string) ([]byte, error) { return nil, nil }
	rec := Reconciler{
		Rex:         rx.Client(),
		Git:         gitOK,
		Projects:    config.Projects{Root: "/src"},
		Run:         run.Settings{Store: newVault(t).store, Date: date},
		KeptTabs:    &KeptTabs{Dir: dir, After: 15 * time.Minute, Now: func() time.Time { return now }},
		Environment: environment.Set{},
	}
	recs := []*record.Record{
		{ID: "web-1", State: note.Done, Kind: record.KindIssue, Repo: "acme/web", Ref: tracker.Ref{Repo: "acme/web", N: 1}, AgentRun: record.AgentRun{Pane: "w1/p1", WS: wsDone}},
		{ID: "web-2", State: note.Dropped, Kind: record.KindIssue, Repo: "acme/web", Ref: tracker.Ref{Repo: "acme/web", N: 2}, AgentRun: record.AgentRun{Pane: "w1/p2", WS: wsDrop}},
		{ID: "web-3", State: note.Done, Kind: record.KindIssue, Repo: "acme/web", Ref: tracker.Ref{Repo: "acme/web", N: 3}, AgentRun: record.AgentRun{Pane: "w1/p3", WS: wsIdle}},
		{ID: "web-4", State: note.InReview, Kind: record.KindIssue, Repo: "acme/web", Ref: tracker.Ref{Repo: "acme/web", N: 4}, AgentRun: record.AgentRun{Pane: "w1/p4", WS: wsReview}},
		{ID: "web-5", State: note.Done, Kind: record.KindIssue, Repo: "acme/web", Ref: tracker.Ref{Repo: "acme/web", N: 5}, AgentRun: record.AgentRun{Pane: "w1/p5", WS: wsRenamed}},
	}

	// First refresh at t0: idle agent's tab closes; working/blocked tabs start their clocks and
	// are not reported yet (under 15m).
	p1 := rec.Gather(t.Context(), recs)
	if err := p1.KeepKeptTabs(); err != nil {
		t.Fatal(err)
	}
	if got := p1.KeptTabs(); len(got) != 0 {
		t.Fatalf("at t0: KeptTabs = %+v, want none", got)
	}
	if w := rx.Writes(); !strings.Contains(w, "close w1/t3\n") {
		t.Fatalf("idle agent's tab w1/t3 was not closed; writes:\n%s", w)
	}
	if w := rx.Writes(); strings.Contains(w, "close w1/t1\n") || strings.Contains(w, "close w1/t2\n") {
		t.Fatalf("working/blocked agent's tab was closed; writes:\n%s", w)
	}
	// Drop web-3's pane/ws as Apply would have done.
	recs[2].Pane, recs[2].WS = "", ""

	// At t0 + 15m (not past 15m): still none reported.
	now = t0.Add(15 * time.Minute)
	p2 := rec.Gather(t.Context(), recs)
	if err := p2.KeepKeptTabs(); err != nil {
		t.Fatal(err)
	}
	if got := p2.KeptTabs(); len(got) != 0 {
		t.Fatalf("at t0+15m: KeptTabs = %+v, want none", got)
	}

	// Switch web-1 from working to blocked on the same pane: the clock keeps t0.
	setStatus("p1", rex.Blocked)

	// At t0 + 16m (past 15m): DONE (web-1) and DROPPED (web-2) appear; IN_REVIEW (web-4) and
	// renamed (web-5) do not.
	now = t0.Add(16 * time.Minute)
	p3 := rec.Gather(t.Context(), recs)
	if err := p3.KeepKeptTabs(); err != nil {
		t.Fatal(err)
	}
	want := []KeptTab{
		{Item: "web-1", Ref: "acme/web#1", Reason: "its worker web-1 in pane w1/p1 is blocked: its tab closes once it is idle or done", Since: t0},
		{Item: "web-2", Ref: "acme/web#2", Reason: "its worker web-2 in pane w1/p2 is blocked: its tab closes once it is idle or done", Since: t0},
	}
	if got := p3.KeptTabs(); !equalKeptTabs(got, want) {
		t.Fatalf("at t0+16m:\ngot  %+v\nwant %+v", got, want)
	}
	if w := rx.Writes(); strings.Contains(w, "close w1/t1\n") || strings.Contains(w, "close w1/t2\n") {
		t.Fatalf("working/blocked agent's tab was closed; writes:\n%s", w)
	}

	// A transient rex failure keeps the stored clock without reporting.
	rx.Edit(func(s *rextest.State) { s.Fail = map[string]string{"session.list_blocks": "rex down"} })
	now = t0.Add(18 * time.Minute)
	p4 := rec.Gather(t.Context(), recs)
	if err := p4.KeepKeptTabs(); err != nil {
		t.Fatal(err)
	}
	if got := p4.KeptTabs(); len(got) != 0 {
		t.Fatalf("on rex failure: KeptTabs = %+v, want none", got)
	}

	// Once rex recovers, web-1's original Since (t0) is still preserved.
	rx.Edit(func(s *rextest.State) { s.Fail = nil })
	now = t0.Add(20 * time.Minute)
	p5 := rec.Gather(t.Context(), recs)
	if err := p5.KeepKeptTabs(); err != nil {
		t.Fatal(err)
	}
	if got := p5.KeptTabs(); !equalKeptTabs(got, want) {
		t.Fatalf("after rex recovery:\ngot  %+v\nwant %+v", got, want)
	}

	// Once web-1's agent becomes idle, its tab closes and only web-2 stays reported.
	setStatus("p1", rex.Idle)
	now = t0.Add(21 * time.Minute)
	p6 := rec.Gather(t.Context(), recs)
	if err := p6.KeepKeptTabs(); err != nil {
		t.Fatal(err)
	}
	if w := rx.Writes(); !strings.Contains(w, "close w1/t1\n") {
		t.Fatalf("web-1's tab did not close once idle; writes:\n%s", w)
	}
	if got := p6.KeptTabs(); !equalKeptTabs(got, want[1:]) {
		t.Fatalf("after web-1 idle:\ngot  %+v\nwant %+v", got, want[1:])
	}
}

// TestKeptTabsTriage also reports a DONE triage record whose own triage agent is still working
// past the configured time, and uses config.DefaultKeptTabAfter (15m) when After is 0.
func TestKeptTabsTriage(t *testing.T) {
	t.Parallel()
	t0 := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	now := t0
	dir := t.TempDir()

	rx := rextest.New(t)
	rx.Edit(func(s *rextest.State) {
		s.Workspace("w1", "web")
		s.Agent(rex.Agent{Kind: "claude", Name: "web-triage-claude-m", Workspace: "w1", Tab: "w1/t1", Pane: "w1/p1", Cwd: "/src/acme/web", Status: rex.Working})
	})

	rec := Reconciler{
		Rex:       rx.Client(),
		Models:    []config.Model{{Name: "m", Channels: []config.Channel{{Harness: "claude"}}}},
		Harnesses: map[string]config.Harness{"claude": {Kind: "claude"}},
		KeptTabs:  &KeptTabs{Dir: dir, Now: func() time.Time { return now }},
	}
	recs := []*record.Record{
		{ID: "web-9", State: note.Done, Kind: record.KindTriage, Repo: "acme/web", Ref: tracker.Ref{Repo: "acme/web", N: 9}, AgentRun: record.AgentRun{Pane: "w1/p1"}},
	}

	p1 := rec.Gather(t.Context(), recs)
	if err := p1.KeepKeptTabs(); err != nil {
		t.Fatal(err)
	}
	if got := p1.KeptTabs(); len(got) != 0 {
		t.Fatalf("at t0: KeptTabs = %+v, want none", got)
	}

	now = t0.Add(16 * time.Minute)
	p2 := rec.Gather(t.Context(), recs)
	if err := p2.KeepKeptTabs(); err != nil {
		t.Fatal(err)
	}
	want := []KeptTab{
		{Item: "web-9", Ref: "acme/web#9", Reason: "its worker web-triage-claude-m in pane w1/p1 is working: its tab closes once it is idle or done", Since: t0},
	}
	if got := p2.KeptTabs(); !equalKeptTabs(got, want) {
		t.Fatalf("at t0+16m:\ngot  %+v\nwant %+v", got, want)
	}
}

// TestKeptTabsMultiPaneClearsClock checks that when CloseOwnTab refuses a multi-pane tab
// (dispatch.ErrOtherPanes) after confirming the agent is idle, the kept-tab clock is cleared
// rather than preserved as an unknown rex error.
func TestKeptTabsMultiPaneClearsClock(t *testing.T) {
	t.Parallel()
	t0 := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	now := t0
	dir := t.TempDir()

	rx := rextest.New(t)
	rx.Edit(func(s *rextest.State) {
		s.Workspace("w1", "web")
		s.Agent(rex.Agent{Kind: "claude", Name: "web-triage-claude-m", Workspace: "w1", Tab: "w1/t1", Pane: "w1/p1", Cwd: "/src/acme/web", Status: rex.Working})
		// A second pane in the same tab causes CloseOwnTab to return ErrOtherPanes once p1 is idle.
		s.Agent(rex.Agent{Kind: "claude", Name: "other", Workspace: "w1", Tab: "w1/t1", Pane: "w1/p2", Cwd: "/src/acme/web", Status: rex.Idle})
	})
	setStatus := func(blockID, status string) {
		rx.Edit(func(s *rextest.State) {
			for i := range s.Sessions[0].Blocks {
				if s.Sessions[0].Blocks[i].ID == blockID {
					s.Sessions[0].Blocks[i].Status = status
				}
			}
		})
	}

	rec := Reconciler{
		Rex:       rx.Client(),
		Models:    []config.Model{{Name: "m", Channels: []config.Channel{{Harness: "claude"}}}},
		Harnesses: map[string]config.Harness{"claude": {Kind: "claude"}},
		KeptTabs:  &KeptTabs{Dir: dir, After: 15 * time.Minute, Now: func() time.Time { return now }},
	}
	recs := []*record.Record{
		{ID: "web-9", State: note.Done, Kind: record.KindTriage, Repo: "acme/web", Ref: tracker.Ref{Repo: "acme/web", N: 9}, AgentRun: record.AgentRun{Pane: "w1/p1"}},
	}

	// At t0: working agent starts clock at t0.
	p1 := rec.Gather(t.Context(), recs)
	if err := p1.KeepKeptTabs(); err != nil {
		t.Fatal(err)
	}

	// At t0+10m: agent is idle, so CloseOwnTab hits ErrOtherPanes and clears the clock.
	setStatus("p1", rex.Idle)
	now = t0.Add(10 * time.Minute)
	p2 := rec.Gather(t.Context(), recs)
	if err := p2.KeepKeptTabs(); err != nil {
		t.Fatal(err)
	}
	if w := rx.Writes(); strings.Contains(w, "close w1/t1\n") {
		t.Fatalf("multi-pane tab was closed; writes:\n%s", w)
	}

	// At t0+12m: agent starts working again; its clock must start fresh at t0+12m.
	setStatus("p1", rex.Working)
	tRestart := t0.Add(12 * time.Minute)
	now = tRestart
	p3 := rec.Gather(t.Context(), recs)
	if err := p3.KeepKeptTabs(); err != nil {
		t.Fatal(err)
	}

	// At t0+20m (only 8m after restart): must not report, proving t0 was cleared.
	now = t0.Add(20 * time.Minute)
	p4 := rec.Gather(t.Context(), recs)
	if err := p4.KeepKeptTabs(); err != nil {
		t.Fatal(err)
	}
	if got := p4.KeptTabs(); len(got) != 0 {
		t.Fatalf("at t0+20m (8m after restart): KeptTabs = %+v, want none", got)
	}

	// At t0+28m (16m after restart): reported with Since == tRestart.
	now = t0.Add(28 * time.Minute)
	p5 := rec.Gather(t.Context(), recs)
	if err := p5.KeepKeptTabs(); err != nil {
		t.Fatal(err)
	}
	want := []KeptTab{
		{Item: "web-9", Ref: "acme/web#9", Reason: "its worker web-triage-claude-m in pane w1/p1 is working: its tab closes once it is idle or done", Since: tRestart},
	}
	if got := p5.KeptTabs(); !equalKeptTabs(got, want) {
		t.Fatalf("at t0+28m:\ngot  %+v\nwant %+v", got, want)
	}
}

// TestKeptTabsOldPanes checks that a finished record's old_panes whose triage agents are still
// working or blocked are tracked and reported per (record, pane), with at most one KeptTab per
// record (the oldest overdue pane), while an open record's old_panes are not reported.
func TestKeptTabsOldPanes(t *testing.T) {
	t.Parallel()
	const wsDone = "/ws/acme/web/issue-1"
	t0 := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	now := t0
	dir := t.TempDir()

	rx := rextest.New(t)
	rx.Edit(func(s *rextest.State) {
		s.Workspace("w1", "web")
		s.Agent(rex.Agent{Kind: "claude", Name: "web-triage-claude-m", Workspace: "w1", Tab: "w1/t1", Pane: "w1/p1", Cwd: "/src/acme/web", Status: rex.Working})
		s.Agent(rex.Agent{Kind: "claude", Name: "web-1", Workspace: "w1", Tab: "w1/t2", Pane: "w1/p2", Cwd: wsDone, Status: rex.Working})
		s.Agent(rex.Agent{Kind: "claude", Name: "web-triage-claude-m", Workspace: "w1", Tab: "w1/t3", Pane: "w1/p3", Cwd: "/src/acme/web", Status: rex.Working})
	})
	setStatus := func(blockID, status string) {
		rx.Edit(func(s *rextest.State) {
			for i := range s.Sessions[0].Blocks {
				if s.Sessions[0].Blocks[i].ID == blockID {
					s.Sessions[0].Blocks[i].Status = status
				}
			}
		})
	}

	gitOK := func(context.Context, ...string) ([]byte, error) { return nil, nil }
	rec := Reconciler{
		Rex:       rx.Client(),
		Git:       gitOK,
		Projects:  config.Projects{Root: "/src"},
		Models:    []config.Model{{Name: "m", Channels: []config.Channel{{Harness: "claude"}}}},
		Harnesses: map[string]config.Harness{"claude": {Kind: "claude"}},
		KeptTabs:  &KeptTabs{Dir: dir, After: 15 * time.Minute, Now: func() time.Time { return now }},
	}
	// web-1 starts with only old pane w1/p1; web-2 is open so its old pane w1/p3 must not report.
	recs := []*record.Record{
		{ID: "web-1", State: note.Done, Kind: record.KindIssue, Repo: "acme/web", Ref: tracker.Ref{Repo: "acme/web", N: 1}, OldPanes: []string{"w1/p1"}},
		{ID: "web-2", State: note.InProgress, Kind: record.KindIssue, Repo: "acme/web", Ref: tracker.Ref{Repo: "acme/web", N: 2}, OldPanes: []string{"w1/p3"}},
	}

	// At t0: web-1's old pane w1/p1 starts its clock at t0.
	p1 := rec.Gather(t.Context(), recs)
	if err := p1.KeepKeptTabs(); err != nil {
		t.Fatal(err)
	}

	// At t0+5m: web-1 also has fresh dispatch pane w1/p2 working, starting its own clock at t0+5m.
	tPane2 := t0.Add(5 * time.Minute)
	now = tPane2
	recs[0].Pane, recs[0].WS = "w1/p2", wsDone
	p2 := rec.Gather(t.Context(), recs)
	if err := p2.KeepKeptTabs(); err != nil {
		t.Fatal(err)
	}

	// At t0+22m: both w1/p1 (22m) and w1/p2 (17m) are past 15m; web-1 is reported once with the
	// oldest pane (w1/p1, Since t0), and open web-2 is not reported.
	now = t0.Add(22 * time.Minute)
	p3 := rec.Gather(t.Context(), recs)
	if err := p3.KeepKeptTabs(); err != nil {
		t.Fatal(err)
	}
	wantOld := []KeptTab{
		{Item: "web-1", Ref: "acme/web#1", Reason: "its worker web-triage-claude-m in pane w1/p1 is working: its tab closes once it is idle or done", Since: t0},
	}
	if got := p3.KeptTabs(); !equalKeptTabs(got, wantOld) {
		t.Fatalf("at t0+22m:\ngot  %+v\nwant %+v", got, wantOld)
	}

	// At t0+23m: w1/p1 becomes idle and closes; w1/p2 immediately takes over with its own Since.
	setStatus("p1", rex.Idle)
	now = t0.Add(23 * time.Minute)
	p4 := rec.Gather(t.Context(), recs)
	if err := p4.KeepKeptTabs(); err != nil {
		t.Fatal(err)
	}
	if w := rx.Writes(); !strings.Contains(w, "close w1/t1\n") {
		t.Fatalf("old pane tab w1/t1 did not close once idle; writes:\n%s", w)
	}
	wantPane2 := []KeptTab{
		{Item: "web-1", Ref: "acme/web#1", Reason: "its worker web-1 in pane w1/p2 is working: its tab closes once it is idle or done", Since: tPane2},
	}
	if got := p4.KeptTabs(); !equalKeptTabs(got, wantPane2) {
		t.Fatalf("at t0+23m:\ngot  %+v\nwant %+v", got, wantPane2)
	}
}

func equalKeptTabs(a, b []KeptTab) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].Item != b[i].Item || a[i].Ref != b[i].Ref || a[i].Reason != b[i].Reason || !a[i].Since.Equal(b[i].Since) {
			return false
		}
	}
	return true
}
