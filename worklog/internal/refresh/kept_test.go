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
		Rex:      rx.Client(),
		Git:      gitOK,
		Projects: config.Projects{Root: "/src"},
		KeptTabs: &KeptTabs{Dir: dir, After: 15 * time.Minute, Now: func() time.Time { return now }},
	}
	recs := []*record.Record{
		{ID: "web-1", State: note.Done, Kind: record.KindIssue, Repo: "acme/web", Ref: tracker.Ref{Repo: "acme/web", N: 1}, Pane: "w1/p1", WS: wsDone},
		{ID: "web-2", State: note.Dropped, Kind: record.KindIssue, Repo: "acme/web", Ref: tracker.Ref{Repo: "acme/web", N: 2}, Pane: "w1/p2", WS: wsDrop},
		{ID: "web-3", State: note.Done, Kind: record.KindIssue, Repo: "acme/web", Ref: tracker.Ref{Repo: "acme/web", N: 3}, Pane: "w1/p3", WS: wsIdle},
		{ID: "web-4", State: note.InReview, Kind: record.KindIssue, Repo: "acme/web", Ref: tracker.Ref{Repo: "acme/web", N: 4}, Pane: "w1/p4", WS: wsReview},
		{ID: "web-5", State: note.Done, Kind: record.KindIssue, Repo: "acme/web", Ref: tracker.Ref{Repo: "acme/web", N: 5}, Pane: "w1/p5", WS: wsRenamed},
	}

	// First refresh at t0: idle agent's tab closes; working/blocked tabs start their clocks and
	// are not reported yet (under 15m).
	p1 := rec.Gather(t.Context(), recs)
	p1.Close()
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
	p2.Close()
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
	p3.Close()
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
	p4.Close()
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
	p5.Close()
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
	p6.Close()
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
		Rex:      rx.Client(),
		Models:   []config.Model{{Name: "m", Channels: []config.Channel{{Harness: "claude"}}}},
		Run:      run.Settings{Harnesses: map[string]config.Harness{"claude": {Kind: "claude"}}},
		KeptTabs: &KeptTabs{Dir: dir, Now: func() time.Time { return now }},
	}
	recs := []*record.Record{
		{ID: "web-9", State: note.Done, Kind: record.KindTriage, Repo: "acme/web", Ref: tracker.Ref{Repo: "acme/web", N: 9}, Pane: "w1/p1"},
	}

	p1 := rec.Gather(t.Context(), recs)
	p1.Close()
	if err := p1.KeepKeptTabs(); err != nil {
		t.Fatal(err)
	}
	if got := p1.KeptTabs(); len(got) != 0 {
		t.Fatalf("at t0: KeptTabs = %+v, want none", got)
	}

	now = t0.Add(16 * time.Minute)
	p2 := rec.Gather(t.Context(), recs)
	p2.Close()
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
