package refresh

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/firefly-engineering/quartermaster/internal/rex"
	"github.com/firefly-engineering/quartermaster/internal/rex/rextest"
	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
)

const reviewerPane = "w1/p5"

// readEnv is a vault with record r-7, whose reviewer runs in reviewerPane.
func readEnv(t *testing.T, fm string) (*vault, *rextest.Fake, Reconciler) {
	t.Helper()
	v := newVault(t)
	v.add("r-7", "kind: issue\ntitle: t\nref: o/r#7\nharness: box\nws: /ws/o/r/issue-7\npane: "+reviewerPane+"\nreview_round: 1\n"+fm)
	rx := rextest.New(t)
	rx.Edit(func(s *rextest.State) {
		s.Agent(rex.Agent{Kind: "claude", Name: "r-7", Workspace: "w1", Tab: "w1/t5", Pane: reviewerPane, Status: rex.Working})
	})
	return v, rx, Reconciler{Rex: rx.Client()}
}

func idle(rx *rextest.Fake) {
	rx.Edit(func(s *rextest.State) {
		for _, sess := range s.Sessions {
			for i := range sess.Blocks {
				sess.Blocks[i].Status = rex.Idle
			}
		}
	})
}

// closeRead is what follows a refresh's mutation.
func (v *vault) closeRead(rec Reconciler) (applied []Applied, skipped []Skipped) {
	v.t.Helper()
	applied, skipped, err := rec.CloseRead(v.t.Context(), v.store, date, "refresh", func(*record.Record) bool { return true })
	if err != nil {
		v.t.Fatal(err)
	}
	return applied, skipped
}

// Once its recommendations are read, whatever they say, a reviewer's tab is closed and the record
// names its pane no more; while it works, on them or after, the tab stays.
func TestCloseReadReviewer(t *testing.T) {
	t.Parallel()
	for name, fm := range map[string]string{
		"refused":   "state: WAITING\nphase: refused\ngate: review\nsummary: \"publish refused: review: x\"\n",
		"published": "state: IN_REVIEW\nphase: published\n",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			v, rx, rec := readEnv(t, fm)
			// It wrote the file and still works: the guard keeps the tab for a later refresh.
			if applied, skipped := v.closeRead(rec); len(applied) != 0 || len(skipped) != 1 || v.get("r-7").Pane != reviewerPane {
				t.Fatalf("a working reviewer: %+v, %+v", applied, skipped)
			}
			idle(rx)
			before := v.get("r-7")
			applied, skipped := v.closeRead(rec)
			if len(applied) != 1 || applied[0].Item != "r-7" || applied[0].Ref != "o/r#7" || applied[0].Tab != "w1/t5" || applied[0].Pane != reviewerPane || len(skipped) != 0 {
				t.Fatalf("applied %+v, skipped %+v", applied, skipped)
			}
			r := v.get("r-7")
			if r.Pane != "" || r.State != before.State || r.Phase != before.Phase || r.Gate != before.Gate {
				t.Errorf("record %+v", r)
			}
			if w := rx.Writes(); !strings.Contains(w, "close w1/t5\n") {
				t.Errorf("rex got %q", w)
			}
			if applied, skipped = v.closeRead(rec); len(applied) != 0 || len(skipped) != 0 {
				t.Errorf("a second time: %+v, %+v", applied, skipped)
			}
		})
	}
	t.Run("not read yet", func(t *testing.T) {
		t.Parallel()
		v, rx, rec := readEnv(t, "state: IN_PROGRESS\nphase: review\n")
		idle(rx)
		if applied, skipped := v.closeRead(rec); len(applied) != 0 || len(skipped) != 0 || v.get("r-7").Pane != reviewerPane {
			t.Errorf("closed before the review: %+v, %+v", applied, skipped)
		}
	})
}

// A pane on another machine is not this rex's, which may have another agent in a pane of that id: no tab
// is closed and no checkout removed for it, and its record says nothing of being blocked.
func TestPaneOnAnotherMachine(t *testing.T) {
	t.Parallel()
	for name, fm := range map[string]string{
		"published": "state: IN_REVIEW\nphase: published\n",
		"done":      "state: DONE\nphase: published\n",
		"working":   "state: IN_PROGRESS\nphase: working\n",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			v, rx, rec := readEnv(t, "machine: shirka\npane_machine: shirka\n"+fm)
			idle(rx)
			if name == "working" {
				rx.Edit(func(s *rextest.State) { s.Sessions[0].Blocks[0].Status = rex.Blocked })
			}
			rec.Run.Away = func(r *record.Record, _ string) bool { return r.Machine == "shirka" }
			rec.Run.PaneAway = func(r *record.Record) bool { return r.PaneMachine == "shirka" }
			before := v.all()
			if applied, _ := v.closeRead(rec); len(applied) != 0 {
				t.Errorf("read: %+v", applied)
			}
			plan := v.gather(rec)
			applied, skipped, err := applyPlan(v, plan)
			if err != nil || len(applied) != 0 {
				t.Errorf("applied %+v, %v", applied, err)
			}
			if name == "done" && (len(skipped) != 1 || !strings.Contains(skipped[0].Reason, "is on machine shirka")) {
				t.Errorf("skipped %+v", skipped)
			}
			if w := rx.Writes(); w != "" || v.all() != before {
				t.Errorf("rex got %q, records:\n%s", w, v.all())
			}
		})
	}
}

// applyPlan is what refresh does with plan.
func applyPlan(v *vault, plan Plan) (applied []Applied, skipped []Skipped, err error) {
	_, err = v.store.Mutate(v.t.Context(), date, "refresh", func(tx *record.Tx) (string, error) {
		var err error
		applied, skipped, err = plan.Apply(tx, date)
		return "refresh", err
	})
	return applied, skipped, err
}

// A pane is dropped under the run lock: another caller may be settling its run.
func TestCloseReadTakesTheRunLock(t *testing.T) {
	t.Parallel()
	v, rx, rec := readEnv(t, "state: IN_REVIEW\nphase: published\n")
	idle(rx)
	ctx, cancel := context.WithCancel(t.Context())
	unlock, err := v.store.Engine.LockRun(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	cancel()
	if _, _, err := rec.CloseRead(ctx, v.store, date, "refresh", func(*record.Record) bool { return true }); !errors.Is(err, context.Canceled) {
		t.Errorf("err %v, want canceled", err)
	}
	if w := rx.Writes(); w != "" || v.get("r-7").Pane != reviewerPane {
		t.Errorf("went on without the lock: rex got %q", w)
	}
}

// An implementer's pane is not a read agent's: a run refused before any review keeps its tab, and
// so does a responder that asks.
func TestReadAgentsPane(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		r    record.Record
		want bool
	}{
		{record.Record{AgentRun: record.AgentRun{Pane: "p", WS: "w", Phase: record.PhaseRefused}}, false},
		{record.Record{AgentRun: record.AgentRun{Pane: "p", WS: "w", Phase: record.PhaseReview, ReviewRound: 1}}, false},
		{record.Record{AgentRun: record.AgentRun{Pane: "p", WS: "w", Phase: record.PhaseQuestion, ReviewRound: 1}}, false},
		{record.Record{AgentRun: record.AgentRun{Pane: "p", WS: "w", Phase: record.PhaseRefused, ReviewRound: 1, ReviewerStopped: "it is idle"}}, false},
		{record.Record{AgentRun: record.AgentRun{WS: "w", Phase: record.PhaseRefused, ReviewRound: 1}}, false},
		{record.Record{AgentRun: record.AgentRun{Pane: "p", WS: "w", Phase: record.PhaseAwaiting, ReviewRound: 2}}, true},
	} {
		if got := c.r.ReadAgentsPane(); got != c.want {
			t.Errorf("%+v: %v", c.r, got)
		}
	}
}
