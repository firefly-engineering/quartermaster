package refresh

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/firefly-engineering/quartermaster/internal/rex/rextest"
	"github.com/firefly-engineering/quartermaster/internal/tracker"
	"github.com/firefly-engineering/quartermaster/internal/tracker/trackertest"
	"github.com/firefly-engineering/quartermaster/worklog/internal/run"
)

func bwRef(task string) tracker.Ref { return tracker.Ref{Repo: "o/r", Task: task} }

// bwVault is a vault with a private task per record: one in progress, one done, one dropped, and a
// second done one.
func bwVault(t *testing.T) *vault {
	v := newVault(t)
	v.add("open1", "state: IN_PROGRESS\nkind: issue\nref: beadwork:o/r/bw-aaaa\ntitle: open one\n")
	v.add("done1", "state: DONE\nkind: issue\nref: beadwork:o/r/bw-bbbb\ntitle: done one\nsummary: shipped\nclosed: 2026-10-01\n")
	v.add("drop1", "state: DROPPED\nkind: issue\nref: beadwork:o/r/bw-cccc\ntitle: dropped one\nsummary: not wanted\nclosed: 2026-10-01\n")
	v.add("done2", "state: DONE\nkind: issue\nref: beadwork:o/r/bw-dddd\ntitle: done two\nsummary: shipped\nclosed: 2026-10-01\n")
	return v
}

func gatherBW(t *testing.T, trk tracker.Tracker) (Plan, []Applied, []Skipped) {
	t.Helper()
	return gatherBWIn(t, bwVault(t), trk)
}

func gatherBWIn(t *testing.T, v *vault, trk tracker.Tracker) (Plan, []Applied, []Skipped) {
	t.Helper()
	plan := v.gather(Reconciler{Tracker: trk, Rex: rextest.New(t).Client()})
	applied, skipped, err := v.apply(plan)
	if err != nil {
		t.Fatal(err)
	}
	return plan, applied, skipped
}

// A task closed in beadwork moves its open item to DONE, the summary naming beadwork's state.
func TestGatherClosedTaskIsEvidenceForDone(t *testing.T) {
	t.Parallel()
	bw := trackertest.New(t)
	bw.Add(tracker.Issue{Ref: bwRef("bw-aaaa"), State: tracker.Closed, Reason: tracker.Completed, URL: "beadwork:o/r/bw-aaaa"})
	bw.Add(tracker.Issue{Ref: bwRef("bw-bbbb"), State: tracker.Closed})
	bw.Add(tracker.Issue{Ref: bwRef("bw-dddd"), State: tracker.Closed})
	_, applied, _ := gatherBW(t, tracker.Router{Beadwork: bw})
	want := []Applied{{Applied: run.Applied{Item: "open1", Ref: "beadwork:o/r/bw-aaaa", From: "IN_PROGRESS", To: "DONE", Summary: "beadwork state closed (completed): beadwork:o/r/bw-aaaa"}}}
	if !slices.EqualFunc(applied, want, equalApplied) {
		t.Errorf("applied %+v", applied)
	}
	if log := bw.Log(); len(log) != 0 {
		t.Errorf("writes %q: the task was closed already", log)
	}
}

// An open task proves nothing about its open item.
func TestGatherOpenTaskLeavesItem(t *testing.T) {
	t.Parallel()
	bw := trackertest.New(t)
	bw.Add(tracker.Issue{Ref: bwRef("bw-aaaa")})
	bw.Add(tracker.Issue{Ref: bwRef("bw-bbbb"), State: tracker.Closed})
	bw.Add(tracker.Issue{Ref: bwRef("bw-dddd"), State: tracker.Closed})
	_, applied, skipped := gatherBW(t, tracker.Router{Beadwork: bw})
	if len(applied) != 0 {
		t.Errorf("applied %+v", applied)
	}
	if len(skipped) != 1 || !strings.Contains(skipped[0].Reason, "is open") {
		t.Errorf("skipped %+v", skipped)
	}
}

// A DONE item closes its open task once, with a reason naming the item; the next refresh finds it
// closed. A DROPPED item's task is never read nor written.
func TestGatherClosesTaskOfDoneItemOnce(t *testing.T) {
	t.Parallel()
	bw := trackertest.New(t)
	bw.Add(tracker.Issue{Ref: bwRef("bw-aaaa")})
	bw.Add(tracker.Issue{Ref: bwRef("bw-bbbb")})
	bw.Add(tracker.Issue{Ref: bwRef("bw-cccc")})
	bw.Add(tracker.Issue{Ref: bwRef("bw-dddd"), State: tracker.Closed})
	trk := tracker.Router{Beadwork: bw}
	v := bwVault(t)
	plan, applied, _ := gatherBWIn(t, v, trk)
	if want := []string{"state beadwork:o/r/bw-bbbb closed worklog record done1 is DONE"}; !slices.Equal(bw.Log(), want) {
		t.Errorf("log %q, want %q", bw.Log(), want)
	}
	if len(applied) != 1 || applied[0].Item != "done1" || applied[0].Task != "beadwork:o/r/bw-bbbb" || applied[0].From != "DONE" || applied[0].To != "DONE" {
		t.Errorf("applied %+v", applied)
	}
	if w := plan.Warnings(); len(w) != 0 {
		t.Errorf("warnings %q", w)
	}
	if slices.Contains(bw.Reads(), bwRef("bw-cccc")) {
		t.Error("the dropped item's task was read")
	}
	_, applied, _ = gatherBWIn(t, v, trk)
	if len(applied) != 0 || len(bw.Log()) != 1 {
		t.Errorf("second refresh applied %+v, log %q", applied, bw.Log())
	}
	is, _ := bw.Issue(t.Context(), bwRef("bw-cccc"))
	if is.State != tracker.Open {
		t.Errorf("dropped item's task %v", is.State)
	}
}

// A bw failure is a warning naming the task, and fails no other step.
func TestGatherTaskCloseFailureIsAWarning(t *testing.T) {
	t.Parallel()
	bw := trackertest.New(t)
	bw.Add(tracker.Issue{Ref: bwRef("bw-aaaa"), State: tracker.Closed, Reason: tracker.Completed})
	bw.Add(tracker.Issue{Ref: bwRef("bw-bbbb")})
	bw.Add(tracker.Issue{Ref: bwRef("bw-dddd")})
	bw.Fail(bwRef("bw-bbbb"), errors.New("bw: offline"))
	plan, applied, _ := gatherBW(t, tracker.Router{Beadwork: bw})
	w := plan.Warnings()
	if len(w) != 1 || !strings.Contains(w[0], "beadwork:o/r/bw-bbbb") || !strings.Contains(w[0], "offline") {
		t.Errorf("warnings %q", w)
	}
	var items []string
	for _, a := range applied {
		items = append(items, a.Item+":"+a.To)
	}
	if want := []string{"done2:DONE", "open1:DONE"}; !slices.Equal(items, want) {
		t.Errorf("applied %v, want %v", items, want)
	}
	if len(plan.Warnings()) != 0 {
		t.Error("warnings were not drained")
	}
}

// With no beadwork tracker built, a DONE item's task is a warning too.
func TestGatherTaskCloseNotAvailable(t *testing.T) {
	t.Parallel()
	plan, _, _ := gatherBW(t, tracker.Router{GitHub: trackertest.New(t)})
	if w := plan.Warnings(); len(w) != 2 || !strings.Contains(w[0], "bw-bbbb") || !strings.Contains(w[0], "not available") {
		t.Errorf("warnings %q", w)
	}
}

// Through the beadwork tracker over a fake bw runner: one `bw close` with the reason, none the
// second time.
func TestGatherClosesTaskThroughBW(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	closed := map[string]bool{"bw-dddd": true}
	var calls []string
	run := func(_ context.Context, _ string, args ...string) ([]byte, error) {
		mu.Lock()
		defer mu.Unlock()
		calls = append(calls, strings.Join(args, " "))
		switch args[0] {
		case "show":
			status := "open"
			if closed[args[1]] {
				status = "closed"
			}
			return []byte(`{"id":"` + args[1] + `","title":"t","status":"` + status + `"}`), nil
		case "close":
			closed[args[1]] = true
		}
		return nil, nil
	}
	bw := tracker.NewBeadwork(run, func(string) (string, error) { return "/co/o/r", nil })
	trk := tracker.Router{Beadwork: bw}
	v := bwVault(t)
	gatherBWIn(t, v, trk)
	gatherBWIn(t, v, trk)
	var closes []string
	for _, c := range calls {
		if strings.HasPrefix(c, "close ") {
			closes = append(closes, c)
		}
	}
	if want := []string{"close bw-bbbb --reason worklog record done1 is DONE"}; !slices.Equal(closes, want) {
		t.Errorf("closes %q, want %q", closes, want)
	}
}
