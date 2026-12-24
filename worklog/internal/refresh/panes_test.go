package refresh

import (
	"slices"
	"testing"
	"time"

	"github.com/firefly-engineering/quartermaster/internal/rex"
	"github.com/firefly-engineering/quartermaster/internal/rex/rextest"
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
	want := []Applied{{Item: "s", From: "IN_PROGRESS", To: "IN_PROGRESS", Blocked: paneBlocked}}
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
