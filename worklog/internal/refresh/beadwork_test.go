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
	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
)

// bwNote is a note with a private task per item: one in progress, one done, one dropped, and a
// second done one.
const bwNote = "# Worklog — 2026-10-18\n\n## 🔄 o/r\n\n### 🔄 What remains\n\n#### 🔄 Agent queue\n\n" +
	"- 🔄 [bw-aaaa](beadwork:o/r/bw-aaaa): open one ^open1\n" +
	"- ✅ [bw-bbbb](beadwork:o/r/bw-bbbb): done one — shipped ^done1\n" +
	"- ❌ [bw-cccc](beadwork:o/r/bw-cccc): dropped one — not wanted ^drop1\n" +
	"- ✅ [bw-dddd](beadwork:o/r/bw-dddd): done two — shipped ^done2\n"

func bwRef(task string) tracker.Ref { return tracker.Ref{Repo: "o/r", Task: task} }

func gatherBW(t *testing.T, trk tracker.Tracker) (Plan, []Applied, []Skipped) {
	t.Helper()
	n, err := note.Parse([]byte(bwNote))
	if err != nil {
		t.Fatal(err)
	}
	plan := Reconciler{Tracker: trk, Rex: rextest.New(t).Client()}.Gather(t.Context(), n)
	_, applied, skipped, err := plan.Apply([]byte(bwNote))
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
	want := []Applied{{Item: "open1", Ref: "beadwork:o/r/bw-aaaa", From: "IN_PROGRESS", To: "DONE",
		Summary: "beadwork state closed (completed): beadwork:o/r/bw-aaaa"}}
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
	plan, applied, _ := gatherBW(t, trk)
	if want := []string{"state beadwork:o/r/bw-bbbb closed worklog item ^done1 is DONE"}; !slices.Equal(bw.Log(), want) {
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
	_, applied, _ = gatherBW(t, trk)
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
	if want := []string{"open1:DONE", "done2:DONE"}; !slices.Equal(items, want) {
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
	gatherBW(t, trk)
	gatherBW(t, trk)
	var closes []string
	for _, c := range calls {
		if strings.HasPrefix(c, "close ") {
			closes = append(closes, c)
		}
	}
	if want := []string{"close bw-bbbb --reason worklog item ^done1 is DONE"}; !slices.Equal(closes, want) {
		t.Errorf("closes %q, want %q", closes, want)
	}
}
