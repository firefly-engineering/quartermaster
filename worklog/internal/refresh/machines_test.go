package refresh

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/firefly-engineering/quartermaster/internal/rex"
	"github.com/firefly-engineering/quartermaster/internal/rex/rextest"
	"github.com/firefly-engineering/quartermaster/internal/tracker"
	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/environment"
	"github.com/firefly-engineering/quartermaster/worklog/internal/environment/environmenttest"
	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
)

const samePane = "w1/p1"

// twoMachines is this machine and shirka, each with an agent in a pane of the same id: here's is agent
// here, and there's agent there, each of the status given.
func twoMachines(t *testing.T, here, there rex.Agent) (v *vault, rxHere, rxThere *rextest.Fake, rec Reconciler) {
	t.Helper()
	fake := func(a rex.Agent) *rextest.Fake {
		f := rextest.New(t)
		a.Kind, a.Workspace, a.Tab, a.Pane = "claude", "w1", "w1/t1", samePane
		f.Edit(func(s *rextest.State) { s.Agent(a) })
		return f
	}
	rxHere, rxThere = fake(here), fake(there)
	rec = Reconciler{Rex: rxHere.Client(), Machines: map[string]rex.Client{"shirka": rxThere.Client()}}
	rec.Run.Away = func(r *record.Record, ws string) bool { return ws != "" && r.Machine != "" }
	rec.Run.PaneAway = func(r *record.Record) bool { return r.PaneMachine != "" }
	return newVault(t), rxHere, rxThere, rec
}

const onShirka = "machine: shirka\npane_machine: shirka\n"

// Two machines with a pane of the same id each: each record is settled from its own.
func TestEachRecordFromItsOwnMachine(t *testing.T) {
	t.Parallel()
	v, rxHere, rxThere, rec := twoMachines(t, rex.Agent{Name: "r-1", Status: rex.Working}, rex.Agent{Name: "r-2", Status: rex.Blocked})
	working := "state: IN_PROGRESS\nkind: issue\npane: " + samePane + "\n"
	v.add("a-here", working)
	v.add("b-there", working+"pane_machine: shirka\n")
	v.run(rec)
	if v.get("a-here").Blocked || !v.get("b-there").Blocked {
		t.Fatalf("blocked there alone: here %v, there %v", v.get("a-here").Blocked, v.get("b-there").Blocked)
	}
	status := func(f *rextest.Fake, s string) {
		f.Edit(func(st *rextest.State) { st.Block(samePane).Status = s })
	}
	status(rxHere, rex.Blocked)
	status(rxThere, rex.Working)
	v.run(rec)
	if !v.get("a-here").Blocked || v.get("b-there").Blocked {
		t.Errorf("blocked here alone: here %v, there %v", v.get("a-here").Blocked, v.get("b-there").Blocked)
	}

	// A pane of a send that is gone there is dropped, though this machine has one of its id, and the
	// other way round.
	rxThere.Edit(func(s *rextest.State) { s.Sessions[0].Blocks = nil })
	v.add("c-there", "state: TODO\nkind: issue\npane: "+samePane+"\npane_machine: shirka\n")
	v.add("d-here", "state: TODO\nkind: issue\npane: "+samePane+"\n")
	v.run(rec)
	if v.get("c-there").Pane != "" || v.get("d-here").Pane != samePane {
		t.Errorf("there %q, here %q", v.get("c-there").Pane, v.get("d-here").Pane)
	}
}

// A finished run's tab is closed on its machine alone, and so is a read responder's.
func TestTabsCloseOnTheirMachine(t *testing.T) {
	t.Parallel()
	for name, fm := range map[string]string{
		"done":      "state: DONE\nphase: published\n",
		"published": "state: IN_REVIEW\nphase: published\nreview_round: 1\n",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			v, rxHere, rxThere, rec := twoMachines(t, rex.Agent{Name: "r-7", Status: rex.Idle}, rex.Agent{Name: "r-7", Status: rex.Idle})
			envThere := environmenttest.New(t)
			rec.Projects = config.Projects{Root: "/src"}
			rec.Environment = environment.Set{Default: environmenttest.New(t), // a reviewer's
				Away:      func(m string) bool { return m == "shirka" },
				Elsewhere: map[string]environment.There{"shirka": {Host: envThere}}}
			v.add("r-7", "kind: issue\ntitle: t\nws: /work/o/r/issue-7\npane: "+samePane+"\n"+onShirka+fm)
			if name == "done" {
				applied, skipped := v.run(rec)
				if r := v.get("r-7"); r.Pane != "" || r.WS != "" {
					t.Errorf("applied %+v, skipped %+v, record %+v", applied, skipped, r)
				}
				if got := envThere.Removed(); len(got) != 1 || got[0].Path != "/work/o/r/issue-7" {
					t.Errorf("removed there %+v", got)
				}
			} else if applied, skipped := v.closeRead(rec); len(applied) != 1 {
				t.Fatalf("applied %+v, skipped %+v", applied, skipped)
			}
			if w := rxThere.Writes(); w != "close w1/t1\n" {
				t.Errorf("there %q", w)
			}
			if w := rxHere.Writes(); w != "" {
				t.Errorf("here %q", w)
			}
			if name == "published" && v.get("r-7").Pane != "" {
				t.Errorf("the pane stays on its record: %+v", v.get("r-7"))
			}
		})
	}
}

// A machine that does not answer leaves its records untouched and is said once, though this one has panes
// of their ids; once it answers, they are gone on with.
func TestSilentMachine(t *testing.T) {
	t.Parallel()
	v, rxHere, rxThere, rec := twoMachines(t, rex.Agent{Name: "r-1", Status: rex.Idle}, rex.Agent{Name: "r-2", Status: rex.Blocked})
	calls, down := 0, true
	run := rxThere.Client().Run
	rec.Machines["shirka"] = rex.Client{Run: func(ctx context.Context, args ...string) ([]byte, error) {
		calls++
		if down {
			return nil, errors.New("no route to shirka")
		}
		return run(ctx, args...)
	}}
	there := "kind: issue\npane: " + samePane + "\n" + onShirka
	v.add("blocked", "state: IN_PROGRESS\n"+there+"blocked: true\n")
	v.add("done", "state: DONE\nws: /work/o/r/issue-1\n"+there)
	v.add("no-pane", "state: DONE\nkind: issue\nws: /work/o/r/issue-2\nmachine: shirka\n")
	v.add("sent", "state: TODO\n"+there)
	v.add("spare", "state: IN_REVIEW\nkind: issue\nphase: published\nspare_ws: /work/o/r/issue-3\nmachine: shirka\n")
	v.add("working", "state: IN_PROGRESS\nws: /work/o/r/issue-4\n"+there)
	before := v.all()

	plan := v.gather(rec)
	applied, skipped, err := v.apply(plan)
	if err != nil || len(applied) != 0 || len(skipped) != 0 || v.all() != before {
		t.Errorf("applied %+v, skipped %+v, %v, records:\n%s", applied, skipped, err, v.all())
	}
	un := plan.Unanswered()
	if len(un) != 1 || un[0].Machine != "shirka" || !strings.Contains(un[0].Reason, "no route to shirka") ||
		!slices.Equal(un[0].Items, []string{"blocked", "done", "no-pane", "sent", "spare", "working"}) {
		t.Errorf("unanswered %+v", un)
	}
	if w := rxHere.Writes(); w != "" || calls != 1 {
		t.Errorf("here %q, %d calls there", w, calls)
	}

	down = false
	plan = v.gather(rec)
	if _, _, err := v.apply(plan); err != nil || len(plan.Unanswered()) != 0 {
		t.Errorf("once it answers: %+v, %v", plan.Unanswered(), err)
	}
	if v.get("working").Blocked != true || v.get("done").Pane != samePane {
		t.Errorf("once it answers, records:\n%s", v.all())
	}
}

// A machine that stops answering midway has nothing of its record moved from then on.
func TestMachineLostMidway(t *testing.T) {
	t.Parallel()
	v, _, rxThere, rec := twoMachines(t, rex.Agent{Name: "r-1", Status: rex.Idle}, rex.Agent{Name: "r-1", Status: rex.Idle})
	calls := 0
	run := rxThere.Client().Run
	rec.Machines["shirka"] = rex.Client{Run: func(ctx context.Context, args ...string) ([]byte, error) {
		if calls++; calls > 1 {
			return nil, errors.New("no route to shirka")
		}
		return run(ctx, args...)
	}}
	v.add("done", "state: DONE\nkind: issue\nws: /work/o/r/issue-1\npane: "+samePane+"\n"+onShirka)
	before := v.all()
	plan := v.gather(rec)
	applied, skipped, err := v.apply(plan)
	if err != nil || len(applied) != 0 || len(skipped) != 0 || v.all() != before || calls != 2 {
		t.Errorf("applied %+v, skipped %+v, %v, %d calls, records:\n%s", applied, skipped, err, calls, v.all())
	}
	if un := plan.Unanswered(); len(un) != 1 || !slices.Equal(un[0].Items, []string{"done"}) {
		t.Errorf("unanswered %+v", un)
	}
}

// A machine that is configured is asked though no record is on it, and one a record names that is not
// configured is none that does not answer: it is warned of.
func TestMachinesAsked(t *testing.T) {
	t.Parallel()
	v, _, _, rec := twoMachines(t, rex.Agent{Status: rex.Idle}, rex.Agent{Status: rex.Idle})
	rec.Machines["mute"] = rex.Client{Run: func(context.Context, ...string) ([]byte, error) { return nil, errors.New("down") }}
	v.add("lost", "state: IN_PROGRESS\nkind: issue\npane: "+samePane+"\npane_machine: gone\n")
	plan := v.gather(rec)
	if un := plan.Unanswered(); len(un) != 1 || un[0].Machine != "mute" || len(un[0].Items) != 0 {
		t.Errorf("unanswered %+v", un)
	}
	if w := plan.Warnings(); len(w) != 1 || !strings.HasPrefix(w[0], "lost: ") || !strings.Contains(w[0], "configure [machine.gone] again") {
		t.Errorf("warnings %q", w)
	}
}

// The records of a machine the configuration lacks follow their issue, and keep what they have there; each is
// warned of once.
func TestMachineNotConfigured(t *testing.T) {
	t.Parallel()
	v, rxHere, _, rec := twoMachines(t, rex.Agent{Name: "r-1", Status: rex.Blocked}, rex.Agent{Status: rex.Idle})
	rec.Environment = environment.Set{Default: environmenttest.New(t), Away: func(m string) bool { return m != "" }}
	rec.Projects = config.Projects{Root: "/src"}
	gh := &fake{t: t, keyOf: ghKey(t), replies: map[string]reply{"o/r#1": {out: issue("CLOSED", "NOT_PLANNED", "")}}}
	rec.Tracker = tracker.NewGitHub(gh.run)
	const gone = "kind: issue\npane: " + samePane + "\nmachine: gone\npane_machine: gone\nenvironment: none\n"
	v.add("closed", "state: IN_REVIEW\nref: o/r#1\nws: /work/o/r/issue-1\n"+gone)
	v.add("working", "state: IN_PROGRESS\nws: /work/o/r/issue-2\n"+gone)
	for range 2 { // the second finds the first DROPPED
		plan := v.gather(rec)
		if _, _, err := v.apply(plan); err != nil {
			t.Fatal(err)
		}
		if w := plan.Warnings(); len(plan.Unanswered()) != 0 || len(w) != 2 || !strings.HasPrefix(w[0], "closed: ") || !strings.HasPrefix(w[1], "working: ") {
			t.Errorf("unanswered %+v, warnings %q", plan.Unanswered(), w)
		}
		c, w := v.get("closed"), v.get("working")
		if c.State != note.Dropped || c.Pane != samePane || c.WS == "" {
			t.Errorf("closed: %+v", c)
		}
		if w.State != note.InProgress || w.Pane != samePane || w.WS == "" || w.Blocked {
			t.Errorf("working: %+v", w)
		}
	}
	if w := rxHere.Writes(); w != "" {
		t.Errorf("here %q", w)
	}
}

// A triage's own pane is asked about, and its tab closed, on the machine its record names, and this machine's
// pane of the same id is left alone. A pane there that is replaced is no old one, as those are this machine's.
func TestTriageTabOnItsMachine(t *testing.T) {
	t.Parallel()
	own := rex.Agent{Name: "r-triage-claude-default", Status: rex.Idle}
	v, rxHere, rxThere, rec := twoMachines(t, own, own)
	rec.Harnesses = map[string]config.Harness{"claude": {Kind: "claude"}}
	rec.Models = []config.Model{{Name: "default", Channels: []config.Channel{{Harness: "claude"}}}}
	v.add("r-1", "state: DONE\nkind: triage\nrepo: o/r\ntitle: t\npane: "+samePane+"\npane_machine: shirka\n")
	applied, skipped := v.run(rec)
	if r := v.get("r-1"); r.Pane != "" || rxThere.Writes() != "close w1/t1\n" || rxHere.Writes() != "" {
		t.Errorf("pane %q, there %q, here %q, applied %+v, skipped %+v", r.Pane, rxThere.Writes(), rxHere.Writes(), applied, skipped)
	}

	r := &record.Record{Kind: record.KindTriage, Pane: samePane, PaneMachine: "shirka"}
	if r.SetPane("w1/p2", ""); len(r.OldPanes) != 0 {
		t.Errorf("old panes %q", r.OldPanes)
	}
}

// An old pane is this machine's, though the record's pane on another has the same id: its tab closes.
func TestOldPaneOfTheSameID(t *testing.T) {
	t.Parallel()
	v, rxHere, rxThere, rec := twoMachines(t, rex.Agent{Name: "gone-on", Status: rex.Idle}, rex.Agent{Name: "r-1", Status: rex.Working})
	v.add("r-1", "state: IN_PROGRESS\nkind: issue\npane: "+samePane+"\npane_machine: shirka\nold_panes: ["+samePane+"]\n")
	v.run(rec)
	if r := v.get("r-1"); len(r.OldPanes) != 0 || r.Pane != samePane || rxThere.Writes() != "" {
		t.Errorf("pane %q, old %q, there %q, here %q", r.Pane, r.OldPanes, rxThere.Writes(), rxHere.Writes())
	}
}

// The times of the panes of a machine that does not answer are kept, and a pane of the same id on another
// machine does not take them over.
func TestSilentMachineKeepsTimes(t *testing.T) {
	t.Parallel()
	v, _, _, rec := twoMachines(t, rex.Agent{Status: rex.Idle}, rex.Agent{Name: "r-1", Status: rex.Blocked})
	now := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	rec.BlockedPanes = &BlockedPanes{Dir: t.TempDir(), After: time.Minute, Now: clock}
	rec.KeptTabs = &KeptTabs{Dir: t.TempDir(), After: time.Minute, Now: clock}
	rec.Run.Published = func(*record.Record) bool { return true }
	v.add("work", "state: IN_REVIEW\nkind: issue\nunattended: true\npane: "+samePane+"\npane_machine: shirka\n")
	v.add("done", "state: DONE\nkind: issue\nws: /work/o/r/issue-1\npane: "+samePane+"\n"+onShirka)
	keep := func() Plan {
		t.Helper()
		plan := v.gather(rec)
		if _, _, err := v.apply(plan); err != nil {
			t.Fatal(err)
		}
		if err := errors.Join(plan.KeepBlockedPanes(), plan.KeepKeptTabs()); err != nil {
			t.Fatal(err)
		}
		return plan
	}
	keep()
	up := rec.Machines["shirka"]
	rec.Machines["shirka"] = rex.Client{Run: func(context.Context, ...string) ([]byte, error) { return nil, errors.New("down") }}
	now = now.Add(time.Hour)
	if plan := keep(); len(plan.KeptTabs()) != 0 || v.get("work").Blocked {
		t.Errorf("while it is down: %+v, blocked %v", plan.KeptTabs(), v.get("work").Blocked)
	}
	rec.Machines["shirka"] = up
	if plan := keep(); len(plan.KeptTabs()) != 1 || !v.get("work").Blocked {
		t.Errorf("the times are lost: %+v, blocked %v", plan.KeptTabs(), v.get("work").Blocked)
	}
	b, err := os.ReadFile(filepath.Join(rec.BlockedPanes.Dir, blockedPanesFile))
	if err != nil || !strings.Contains(string(b), "shirka:"+samePane) {
		t.Errorf("%s, %v", b, err)
	}
}
