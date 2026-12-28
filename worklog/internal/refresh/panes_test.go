package refresh

import (
	"slices"
	"testing"
	"time"

	"github.com/firefly-engineering/quartermaster/internal/rex"
	"github.com/firefly-engineering/quartermaster/internal/rex/rextest"
	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
	"github.com/firefly-engineering/quartermaster/worklog/internal/run"
)

func TestBlockedPane(t *testing.T) {
	t.Parallel()
	rx := rextest.New(t)
	agent := func(status string) {
		rx.Edit(func(s *rextest.State) {
			s.Agent(rex.Agent{Kind: "claude", Workspace: "w1", Tab: "w1/t1", Pane: "w1/p1", Status: status})
		})
	}
	agent(rex.Blocked)
	v := newVault(t)
	now := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	v.store.Now = func() time.Time { return now }
	v.add("s", "state: IN_PROGRESS\nkind: issue\npane: w1/p1\n")
	r := Reconciler{Rex: rx.Client()}

	applied, _ := v.run(r)
	want := []Applied{{Applied: run.Applied{Item: "s", From: "IN_PROGRESS", To: "IN_PROGRESS"}, Blocked: paneBlocked}}
	if !slices.EqualFunc(applied, want, equalApplied) {
		t.Fatalf("applied %+v", applied)
	}
	if got := v.get("s"); !got.Blocked || got.WaitingSince != "2026-12-24 10:00:00" {
		t.Fatalf("blocked record: %+v", got)
	}

	now = now.Add(time.Hour)
	before := v.all()
	if applied, _ := v.run(r); len(applied) != 0 || v.all() != before {
		t.Errorf("a second refresh changed something: %+v", applied)
	}

	rx = rextest.New(t)
	agent(rex.Working)
	v.run(Reconciler{Rex: rx.Client()})
	if got := v.get("s"); got.Blocked || got.WaitingSince != "" || got.Pane != "w1/p1" {
		t.Errorf("working again: %+v", got)
	}
}

func TestBlockedPaneGone(t *testing.T) {
	t.Parallel()
	rx := rextest.New(t)
	rx.Edit(func(s *rextest.State) {
		s.Pane(rex.Pane{ID: "w1/p2", Workspace: "w1", Tab: "w1/t2"})
	})
	v := newVault(t)
	v.add("gone", "state: TODO\nkind: send\npane: w1/p1\nblocked: true\nwaiting_since: \"2026-12-24 10:00:00\"\n")
	refused := "state: WAITING\nkind: issue\nsummary: 'publish refused: deny: x'\npublish: refused\n"
	v.add("closed-tab", refused+"pane: w1/p3\n")
	v.add("open-tab", refused+"pane: w1/p2\n")
	v.run(Reconciler{Rex: rx.Client()})
	if got := v.get("gone"); got.Blocked || got.WaitingSince != "" {
		t.Errorf("gone: %+v", got)
	}
	if got := v.get("closed-tab"); got.Pane != "" {
		t.Errorf("a refused publish keeps a pane rex lost: %+v", got)
	}
	if got := v.get("open-tab"); got.Pane != "w1/p2" {
		t.Errorf("open tab: %+v", got)
	}
}

// TestBlockedPaneGracePeriod checks that a sandboxed, unattended record's blocked pane waits
// past BlockedPanes.After before refresh sets blocked: true (leaving the vault untouched
// meanwhile), while an attended or unsandboxed record is marked blocked on the first reconcile.
func TestBlockedPaneGracePeriod(t *testing.T) {
	t.Parallel()
	t0 := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
	now := t0
	dir := t.TempDir()

	rx := rextest.New(t)
	rx.Edit(func(s *rextest.State) {
		s.Agent(rex.Agent{Kind: "claude", Workspace: "w1", Tab: "w1/t1", Pane: "w1/p1", Status: rex.Blocked})
		s.Agent(rex.Agent{Kind: "claude", Workspace: "w1", Tab: "w1/t2", Pane: "w1/p2", Status: rex.Blocked})
		s.Agent(rex.Agent{Kind: "claude", Workspace: "w1", Tab: "w1/t3", Pane: "w1/p3", Status: rex.Blocked})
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

	v := newVault(t)
	v.store.Now = func() time.Time { return now }
	// boxed-unattended: sandboxed + unattended -> waits past 2m.
	v.add("boxed-unattended", "state: IN_PROGRESS\nkind: issue\npane: w1/p1\nws: /ws/o/r/issue-1\nharness: box\nunattended: true\n")
	// boxed-attended: sandboxed + attended -> immediate.
	v.add("boxed-attended", "state: IN_PROGRESS\nkind: issue\npane: w1/p2\nws: /ws/o/r/issue-2\nharness: box\n")
	// plain-unattended: unsandboxed + unattended -> immediate.
	v.add("plain-unattended", "state: IN_PROGRESS\nkind: issue\npane: w1/p3\nws: /ws/o/r/issue-3\nharness: plain\nunattended: true\n")

	harnesses := map[string]config.Harness{
		"box":   {Kind: "claude", Sandbox: config.SandboxPlaypen},
		"plain": {Kind: "claude"},
	}
	reconcile := func() []Applied {
		t.Helper()
		r := Reconciler{
			Rex:          rx.Client(),
			Run:          run.Settings{Published: boxedBy(harnesses)},
			BlockedPanes: &BlockedPanes{Dir: dir, After: 2 * time.Minute, Now: func() time.Time { return now }},
		}
		plan := v.gather(r)
		var applied []Applied
		if _, err := v.store.Mutate(t.Context(), date, "refresh", func(tx *record.Tx) (string, error) {
			var err error
			applied, _, err = plan.Apply(tx, date)
			return "refresh", err
		}); err != nil {
			t.Fatal(err)
		}
		if err := plan.KeepBlockedPanes(); err != nil {
			t.Fatal(err)
		}
		return applied
	}

	// At t0: attended and unsandboxed are marked blocked at once; sandboxed unattended is not.
	reconcile()
	if got := v.get("boxed-unattended"); got.Blocked || got.WaitingSince != "" {
		t.Fatalf("at t0: boxed-unattended should not be blocked: %+v", got)
	}
	if got := v.get("boxed-attended"); !got.Blocked {
		t.Fatalf("at t0: boxed-attended should be blocked immediately: %+v", got)
	}
	if got := v.get("plain-unattended"); !got.Blocked {
		t.Fatalf("at t0: plain-unattended should be blocked immediately: %+v", got)
	}

	// At t0 + 2m (not strictly past 2m): still not blocked; vault untouched.
	now = t0.Add(2 * time.Minute)
	before := v.all()
	if applied := reconcile(); len(applied) != 0 || v.all() != before {
		t.Fatalf("at t0+2m: changed vault: %+v", applied)
	}

	// Transient rex failure preserves the clock without marking blocked.
	rx.Edit(func(s *rextest.State) { s.Fail = map[string]string{"session.list_blocks": "rex down"} })
	now = t0.Add(2*time.Minute + 10*time.Second)
	reconcile()
	if got := v.get("boxed-unattended"); got.Blocked {
		t.Fatalf("on rex failure: boxed-unattended became blocked: %+v", got)
	}
	rx.Edit(func(s *rextest.State) { s.Fail = nil })

	// At t0 + 2m20s (past 2m): now marked blocked.
	now = t0.Add(2*time.Minute + 20*time.Second)
	applied := reconcile()
	want := []Applied{{Applied: run.Applied{Item: "boxed-unattended", From: "IN_PROGRESS", To: "IN_PROGRESS"}, Blocked: paneBlocked}}
	if !slices.EqualFunc(applied, want, equalApplied) {
		t.Fatalf("at t0+2m20s: applied %+v, want %+v", applied, want)
	}
	if got := v.get("boxed-unattended"); !got.Blocked || got.WaitingSince == "" {
		t.Fatalf("at t0+2m20s: boxed-unattended = %+v", got)
	}

	// Returning to working clears blocked and resets the timer.
	setStatus("p1", rex.Working)
	now = t0.Add(3 * time.Minute)
	reconcile()
	if got := v.get("boxed-unattended"); got.Blocked || got.WaitingSince != "" {
		t.Fatalf("when working again: %+v", got)
	}

	// Blocking again starts a fresh timer at t1.
	t1 := t0.Add(5 * time.Minute)
	now = t1
	setStatus("p1", rex.Blocked)
	reconcile()
	now = t1.Add(time.Minute)
	reconcile()
	if got := v.get("boxed-unattended"); got.Blocked {
		t.Fatalf("at t1+1m (fresh timer): boxed-unattended became blocked: %+v", got)
	}
	now = t1.Add(2*time.Minute + time.Second)
	reconcile()
	if got := v.get("boxed-unattended"); !got.Blocked {
		t.Fatalf("at t1+2m1s: boxed-unattended should be blocked: %+v", got)
	}
}

// TestBlockedPaneNoStateDir: with no state directory no time can be kept, so a sandboxed,
// unattended record's blocked pane is marked on the first reconcile, as an attended one is,
// rather than restarting its clock at every refresh and never being marked.
func TestBlockedPaneNoStateDir(t *testing.T) {
	t.Parallel()
	harnesses := map[string]config.Harness{"box": {Kind: "claude", Sandbox: config.SandboxPlaypen}}
	for _, c := range []struct {
		name string
		bp   *BlockedPanes
	}{{"nil", nil}, {"empty dir", &BlockedPanes{After: time.Hour}}} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			rx := rextest.New(t)
			rx.Edit(func(s *rextest.State) {
				s.Agent(rex.Agent{Kind: "claude", Workspace: "w1", Tab: "w1/t1", Pane: "w1/p1", Status: rex.Blocked})
			})
			v := newVault(t)
			v.add("boxed", "state: IN_PROGRESS\nkind: issue\npane: w1/p1\nws: /ws/o/r/issue-1\nharness: box\nunattended: true\n")
			v.run(Reconciler{Rex: rx.Client(), Run: run.Settings{Published: boxedBy(harnesses)}, BlockedPanes: c.bp})
			if got := v.get("boxed"); !got.Blocked {
				t.Fatalf("boxed = %+v, want blocked", got)
			}
		})
	}
}
