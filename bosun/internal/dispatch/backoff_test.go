package dispatch

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/firefly-engineering/quartermaster/bosun/internal/automerge"
	"github.com/firefly-engineering/quartermaster/bosun/internal/backoff"
	"github.com/firefly-engineering/quartermaster/bosun/internal/events"
	"github.com/firefly-engineering/quartermaster/bosun/internal/stale"
	"github.com/firefly-engineering/quartermaster/bosun/internal/worklog"
	"github.com/firefly-engineering/quartermaster/internal/tracker"
	"github.com/firefly-engineering/quartermaster/internal/tracker/trackertest"
	"github.com/firefly-engineering/quartermaster/internal/vocab"
)

// TestUnblockBacksOffAnUnchangedPR ticks every 5 minutes with a fake clock over a green PR: it is
// read at gaps of 5, 10, 20, 40, 80 minutes and then every 120, never past the cap, and a new
// comment resets it to the tick.
func TestUnblockBacksOffAnUnchangedPR(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 1, 1, 9, 0, 0, 0, time.UTC)
	store, err := backoff.Open(t.TempDir()+"/"+backoff.File, 5*time.Minute, 2*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	store.Now = func() time.Time { return now }
	rv := &reviews{prs: map[string][]automerge.Open{"o/r": {pr(5, "sha1")}},
		checks: map[string][]automerge.Check{"sha1": {green("lint")}}}
	n := &notes{day: worklog.Day{Items: []worklog.Item{inReview("o/r", "r-5", 5)}}}
	cfg := ghCfg(4, "o/r")
	var reads []int
	tick := func(min int) {
		t.Helper()
		now = time.Date(2026, 1, 1, 9, 0, 0, 0, time.UTC).Add(time.Duration(min) * time.Minute)
		before := len(rv.calls)
		p := Pass{Notes: n, Reviews: rv, GitHub: trackertest.New(t), Out: &strings.Builder{}, Backoff: store}
		if err := p.Run(t.Context(), cfg); err != nil {
			t.Fatal(err)
		}
		if len(rv.calls) > before {
			reads = append(reads, min)
		}
	}
	for m := 0; m <= 360; m += 5 {
		tick(m)
	}
	want := []int{0, 5, 15, 35, 75, 155, 275}
	if !slices.Equal(reads, want) {
		t.Fatalf("read at %v, want %v", reads, want)
	}
}

// TestUnblockChangeResetsInterval: a push, or a new comment, changes what was read and resets the
// interval to the tick. The comment here is one the note already records as handled, so the
// reset alone shows.
func TestUnblockChangeResetsInterval(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 1, 1, 9, 0, 0, 0, time.UTC)
	store, err := backoff.Open(t.TempDir()+"/"+backoff.File, 5*time.Minute, 2*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	store.Now = func() time.Time { return now }
	rv := &reviews{prs: map[string][]automerge.Open{"o/r": {pr(5, "sha1")}},
		checks: map[string][]automerge.Check{"sha1": {green("lint")}, "sha2": {green("lint")}}}
	n := &notes{day: worklog.Day{Items: []worklog.Item{inReview("o/r", "r-5", 5)}}}
	cfg := ghCfg(4, "o/r")
	var reads []int
	tick := func(min int) {
		now = time.Date(2026, 1, 1, 9, 0, 0, 0, time.UTC).Add(time.Duration(min) * time.Minute)
		before := len(rv.calls)
		p := Pass{Notes: n, Reviews: rv, GitHub: trackertest.New(t), Out: &strings.Builder{}, Backoff: store}
		if err := p.Run(t.Context(), cfg); err != nil {
			t.Fatal(err)
		}
		if len(rv.calls) > before {
			reads = append(reads, min)
		}
	}
	for m := 0; m <= 60; m += 5 {
		tick(m)
	}
	rv.comments = map[int][]automerge.Comment{5: {comment("c1")}}
	n.day.Parts = []worklog.Part{{Repo: "o/r", N: 1, Kind: PartKind, Title: PartTitle, Body: "- r-5 comment c1"}}
	for m := 65; m <= 120; m += 5 {
		tick(m)
	}
	rv.prs["o/r"] = []automerge.Open{pr(5, "sha2")} // then a push, all green
	for m := 125; m <= 180; m += 5 {
		tick(m)
	}
	want := []int{0, 5, 15, 35, 75, 80, 90, 110, 150, 155, 165}
	if !slices.Equal(reads, want) {
		t.Fatalf("read at %v, want %v", reads, want)
	}
}

// TestUnblockDropsRefsNoLongerWatched: an item that left IN_REVIEW takes its state with it.
func TestUnblockDropsRefsNoLongerWatched(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 1, 1, 9, 0, 0, 0, time.UTC)
	store, err := backoff.Open(t.TempDir()+"/"+backoff.File, 5*time.Minute, 2*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	store.Now = func() time.Time { return now }
	rv := &reviews{prs: map[string][]automerge.Open{"o/r": {pr(5, "sha1")}},
		checks: map[string][]automerge.Check{"sha1": {green("lint")}}}
	day := worklog.Day{Items: []worklog.Item{inReview("o/r", "r-5", 5)}}
	run := func() {
		p := Pass{Notes: &notes{day: day}, Reviews: rv, GitHub: trackertest.New(t), Out: &strings.Builder{}, Backoff: store}
		if err := p.Run(t.Context(), ghCfg(4, "o/r")); err != nil {
			t.Fatal(err)
		}
	}
	run()
	if store.Due(watchKey("o/r", "r-5")) {
		t.Fatal("the PR was read and should wait")
	}
	day.Items[0].State = "DONE"
	run()
	if !store.Due(watchKey("o/r", "r-5")) {
		t.Fatal("the item is no longer in review and its state stays")
	}
}

// openBackoff opens a temporary backoff.Store with a 5-minute base interval and fake clock now.
func openBackoff(t *testing.T, maxWait time.Duration, now *time.Time) *backoff.Store {
	t.Helper()
	s, err := backoff.Open(t.TempDir()+"/"+backoff.File, 5*time.Minute, maxWait)
	if err != nil {
		t.Fatal(err)
	}
	s.Now = func() time.Time { return *now }
	return s
}

// TestFailedPickBacksOffAndPreservesErrorEvent: two projects sharing global max 1, the first-ranked
// issue always failing. It takes its slot on the pass it fails, then backs off (doubling up to max,
// active or not) so the other project's issue starts on the next tick, printing when it is next
// tried. The project's error event carries backoff wording, replaces a solved auto-merge error,
// stays open under the same id across backed-off ticks (even while the wait expires under a cap,
// preflight hold, ritual or auto-merge clear), and closes once the dispatch succeeds.
func TestFailedPickBacksOffAndPreservesErrorEvent(t *testing.T) {
	t.Parallel()
	start := time.Date(2026, 12, 24, 9, 0, 0, 0, time.UTC)
	now := start
	store := openBackoff(t, time.Hour, &now)
	store.Active = true // active does not shorten a failure wait

	gh := trackertest.New(t)
	gh.Add(ready("o/a", 1))
	gh.Add(ready("o/b", 1))
	en := &eventNotes{notes: &notes{
		failDisp: map[string]error{"a-1": errors.New("no machine has gpu")},
		closed:   map[string]worklog.Item{},
	}}
	cfg := ghCfg(1, "o/a", "o/b")

	openErrors := func() []worklog.Item {
		var items []worklog.Item
		for _, it := range en.day.Items {
			if strings.HasPrefix(it.ID, "bosun-error-") {
				items = append(items, it)
			}
		}
		return items
	}
	wantSingleError := func(step, wantSubstr string) {
		t.Helper()
		errs := openErrors()
		if len(errs) != 1 || errs[0].ID != "bosun-error-o-a" {
			t.Fatalf("%s: open errors %+v, want [bosun-error-o-a]", step, errs)
		}
		if !strings.Contains(errs[0].Title, wantSubstr) {
			t.Fatalf("%s: error title %q, want %q", step, errs[0].Title, wantSubstr)
		}
	}

	tickWith := func(min int, preflight map[string][]string, before func(events.Sink), rituals worklog.Rituals) ([]string, string, error) {
		t.Helper()
		now = start.Add(time.Duration(min) * time.Minute)
		en.log = nil
		rec := events.New(nil)
		if before != nil {
			before(rec)
		} else {
			// Simulate auto-merge running cleanly for o/a before dispatch in the same tick.
			rec.Clear(events.Error, "o/a")
		}
		var out strings.Builder
		p := Pass{Notes: en, GitHub: gh, Out: &out, Events: rec, Backoff: store,
			Rituals: rituals, Preflight: preflight}
		err := p.Run(t.Context(), cfg)
		if ferr := rec.Flush(t.Context(), en); ferr != nil {
			t.Fatal(ferr)
		}
		return dispatched(en.notes), out.String(), err
	}
	tick := func(min int) ([]string, string, error) { return tickWith(min, nil, nil, quotaRituals) }

	// Tick 0 (0m): auto-merge failed first, and o/a#1 also fails dispatch (taking the single slot).
	got, _, err := tickWith(0, nil, func(s events.Sink) {
		s.Raise(events.PassFailed("auto-merge", "o/a", errors.New("gh timeout")))
	}, quotaRituals)
	if err == nil || len(got) != 0 {
		t.Fatalf("t=0m: dispatched %q, err %v; want failure and no dispatch", got, err)
	}
	wantSingleError("t=0m", "auto-merge")

	// Tick 1 (5m): auto-merge is clean now, o/a#1 is backed off until 09:10:00Z and takes no slot,
	// so o/b#1 is dispatched. o/a's error event updates to the pick failure with backoff wording
	// under the same id.
	got, out, err := tick(5)
	if err != nil || !slices.Equal(got, []string{"dispatch b-1 fresh"}) {
		t.Fatalf("t=5m: dispatched %q, err %v; want b-1 dispatched", got, err)
	}
	if !strings.Contains(out, "dispatch: o/a#1: backed off until 2026-12-24T09:10:00Z\n") {
		t.Fatalf("t=5m: out %q, want backed-off line with next try time", out)
	}
	wantSingleError("t=5m", "no machine has gpu; backed off, fix the cause and start it by hand or drop its entry in backoff.json to retry sooner")

	// Tick at 12m (AFTER the 10m wait ended!): o/b#1 is IN_PROGRESS holding the global cap, so o/a
	// is not looked at; the unresolved failure entry still keeps bosun-error-o-a open (no clear, no -again-2).
	en.day.Items = append(en.day.Items, worklog.Item{
		Repo: "o/b", Kind: vocab.KindIssue, ID: "b-1", State: vocab.InProgress, Ref: "o/b#1",
		Dispatch: &vocab.Marker{Ws: "/w/b-1"}, Phase: vocab.PhaseWorking,
	})
	got, _, err = tick(12)
	if err != nil || len(got) != 0 {
		t.Fatalf("t=12m: dispatched %q, err %v; want none (capped)", got, err)
	}
	wantSingleError("t=12m (capped after wait ended)", "backed off")

	// Tick at 13m: global ritual holds everything after the wait ended; error event still stays open.
	globalDue := quotaRituals
	globalDue.States = []worklog.Ritual{{Name: "vpn", Scope: "global", Due: true, Why: "off"}}
	got, _, err = tickWith(13, nil, nil, globalDue)
	if err != nil || len(got) != 0 {
		t.Fatalf("t=13m: dispatched %q, err %v; want none (global ritual)", got, err)
	}
	wantSingleError("t=13m (global ritual after wait ended)", "backed off")

	// Mark b-1 IN_REVIEW so the global slot is free again.
	for i := range en.day.Items {
		if en.day.Items[i].ID == "b-1" {
			en.day.Items[i].State = vocab.InReview
		}
	}

	// Tick at 14m: preflight holds the harness after the wait ended; error event still stays open.
	got, _, err = tickWith(14, map[string][]string{worklog.PreflightKey("", "agy"): {"harness agy: missing"}}, nil, quotaRituals)
	if err != nil || len(got) != 0 {
		t.Fatalf("t=14m: dispatched %q, err %v; want none (preflight hold)", got, err)
	}
	wantSingleError("t=14m (preflight hold after wait ended)", "backed off")

	// Tick at 15m: o/a#1 is retried, fails again; interval doubles to 20m (next at 35m).
	got, _, err = tick(15)
	if err == nil || len(got) != 0 {
		t.Fatalf("t=15m: dispatched %q, err %v; want retry failure", got, err)
	}
	wantSingleError("t=15m", "backed off")

	// Ticks at 20m, 25m, 30m: backed off for 20m, not tried; error event stays open.
	for _, m := range []int{20, 25, 30} {
		got, out, err = tick(m)
		if err != nil || len(got) != 0 {
			t.Fatalf("t=%dm: dispatched %q, err %v; want backed off", m, got, err)
		}
		if !strings.Contains(out, "dispatch: o/a#1: backed off until 2026-12-24T09:35:00Z\n") {
			t.Fatalf("t=%dm: out %q, want backed-off line", m, out)
		}
		wantSingleError("t="+time.Duration(m).String(), "backed off")
	}

	// Tick at 35m: backoff over -> fix the cause -> o/a#1 succeeds, backoff forgotten, error event closes.
	en.failDisp = nil
	got, _, err = tick(35)
	if err != nil || !slices.Equal(got, []string{"dispatch a-1 fresh"}) {
		t.Fatalf("t=35m: dispatched %q, err %v; want a-1 dispatched", got, err)
	}
	if _, ok := store.Failure(pickRepoPrefix("o/a")); ok {
		t.Error("backoff was not forgotten after successful dispatch")
	}
	if errs := openErrors(); len(errs) != 0 {
		t.Errorf("t=35m: open errors %+v, want closed", errs)
	}
}

// TestPickWaitsDoNotBackOff: a full environment, an unprepared template, busy machines and a
// record claimed meanwhile are waits, not failures, so the issue is tried again on the next tick.
func TestPickWaitsDoNotBackOff(t *testing.T) {
	t.Parallel()
	cases := map[string]error{
		"full environment":  fullEnv("r-1"),
		"template not made": errors.Join(worklog.ErrNotReady, errors.New("environment box is not prepared")),
		"busy machines":     busyMachines("r-1"),
		"home machine busy": errors.Join(worklog.ErrHomeBusy, worklog.ErrBusy),
		"claimed meanwhile": worklog.ErrClaimed,
	}
	for name, waitErr := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			now := time.Date(2026, 12, 24, 9, 0, 0, 0, time.UTC)
			store := openBackoff(t, time.Hour, &now)
			gh := trackertest.New(t)
			gh.Add(ready("o/r", 1))
			n := &notes{failDisp: map[string]error{"r-1": waitErr}}
			cfg := boxed(ghCfg(1, "o/r"), "o/r")
			if err := (Pass{Notes: n, GitHub: gh, Out: &strings.Builder{}, Backoff: store}).Run(t.Context(), cfg); err != nil {
				t.Fatalf("t=0m: unexpected error %v", err)
			}
			if store.Waiting(pickKey("o/r", ready("o/r", 1).Ref)) {
				t.Fatal("wait backed off the issue")
			}
			now = now.Add(5 * time.Minute)
			n.failDisp = nil
			n.log = nil
			if err := (Pass{Notes: n, GitHub: gh, Out: &strings.Builder{}, Backoff: store}).Run(t.Context(), cfg); err != nil {
				t.Fatalf("t=5m: unexpected error %v", err)
			}
			if got := dispatched(n); !slices.Equal(got, []string{"dispatch r-1 fresh"}) {
				t.Errorf("t=5m: dispatched %q, want r-1 retried on the next tick", got)
			}
		})
	}
}

// TestFailedBatchBacksOffItsIssues: a failed batch backs off every issue it would have started,
// frees the slot on the following tick, keeps the project's error event open, still backs off a
// remaining member if the other leaves, and forgets every member once the batch succeeds.
func TestFailedBatchBacksOffItsIssues(t *testing.T) {
	t.Parallel()
	start := time.Date(2026, 12, 24, 9, 0, 0, 0, time.UTC)
	now := start
	store := openBackoff(t, time.Hour, &now)

	gh := trackertest.New(t)
	gh.Add(under(ready("o/a", 1), "o/a", 90))
	gh.Add(under(ready("o/a", 2), "o/a", 90))
	gh.Add(ready("o/b", 1))
	en := &eventNotes{notes: &notes{
		failDisp: map[string]error{"bosun-batch-a-1": errors.New("broken setup")},
		closed:   map[string]worklog.Item{},
	}}
	cfg := ghCfg(1, "o/a", "o/b")

	tick := func(min int) ([]string, error) {
		t.Helper()
		now = start.Add(time.Duration(min) * time.Minute)
		en.log = nil
		rec := events.New(nil)
		err := (Pass{Notes: en, GitHub: gh, Out: &strings.Builder{}, Events: rec, Backoff: store}).Run(t.Context(), cfg)
		if ferr := rec.Flush(t.Context(), en); ferr != nil {
			t.Fatal(ferr)
		}
		return dispatched(en.notes), err
	}

	// Tick 0: batch fails, takes the 1 slot, backs off both #1 and #2.
	if got, err := tick(0); err == nil || len(got) != 0 {
		t.Fatalf("t=0m: dispatched %q, err %v", got, err)
	}
	if !store.Waiting(pickKey("o/a", ready("o/a", 1).Ref)) || !store.Waiting(pickKey("o/a", ready("o/a", 2).Ref)) {
		t.Fatal("both members of the failed batch must be backed off")
	}

	// Tick 1 (5m): batch is skipped without taking a slot, so o/b#1 starts; o/a's error stays open.
	if got, err := tick(5); err != nil || !slices.Equal(got, []string{"dispatch b-1 fresh"}) {
		t.Fatalf("t=5m: dispatched %q, err %v; want b-1", got, err)
	}
	en.day.Items = append(en.day.Items, worklog.Item{Repo: "o/b", Kind: vocab.KindIssue, ID: "b-1", State: vocab.InReview, Ref: "o/b#1"})
	if !slices.ContainsFunc(en.day.Items, func(it worklog.Item) bool { return it.ID == "bosun-error-o-a" }) {
		t.Fatalf("t=5m: bosun-error-o-a was closed: %+v", en.day.Items)
	}

	// Still at 5m, if #1 is no longer ready, #2 alone is still backed off.
	ghSolo := trackertest.New(t)
	ghSolo.Add(ready("o/a", 2))
	en.log = nil
	if err := (Pass{Notes: en, GitHub: ghSolo, Out: &strings.Builder{}, Backoff: store}).Run(t.Context(), ghCfg(1, "o/a")); err != nil {
		t.Fatalf("solo check: %v", err)
	}
	if got := dispatched(en.notes); len(got) != 0 {
		t.Fatalf("t=5m solo #2 dispatched %q, want backed off", got)
	}

	// Tick at 10m: backoff over, batch succeeds -> both #1 and #2 are forgotten and error closes.
	en.failDisp = nil
	if got, err := tick(10); err != nil || !slices.Equal(got, []string{"dispatch bosun-batch-a-1 fresh"}) {
		t.Fatalf("t=10m: dispatched %q, err %v; want batch dispatched", got, err)
	}
	if store.Has(pickKey("o/a", ready("o/a", 1).Ref)) || store.Has(pickKey("o/a", ready("o/a", 2).Ref)) {
		t.Error("batch members still in backoff after successful dispatch")
	}
	if slices.ContainsFunc(en.day.Items, func(it worklog.Item) bool { return it.ID == "bosun-error-o-a" }) {
		t.Errorf("t=10m: bosun-error-o-a stayed open: %+v", en.day.Items)
	}
}

// TestFailedPickStaleClockSurvivesBackoff: a backed-off failing issue keeps the same skip reason,
// so its stale clock runs continuously from the first failure instead of restarting on retry.
func TestFailedPickStaleClockSurvivesBackoff(t *testing.T) {
	t.Parallel()
	start := time.Date(2026, 12, 24, 9, 0, 0, 0, time.UTC)
	now := start
	bo := openBackoff(t, 2*time.Hour, &now)
	stalePath := t.TempDir() + "/" + stale.File

	gh := trackertest.New(t)
	gh.Add(ready("o/r", 1))
	en := &eventNotes{notes: &notes{
		failDisp: map[string]error{"r-1": errors.New("no rex")},
		closed:   map[string]worklog.Item{},
	}}
	cfg := ghCfg(2, "o/r")

	tick := func(min int) {
		t.Helper()
		now = start.Add(time.Duration(min) * time.Minute)
		st, err := stale.Open(stalePath, 30*time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		st.Now = func() time.Time { return now }
		rec := events.New(nil)
		_ = (Pass{Notes: en, GitHub: gh, Out: &strings.Builder{}, Events: rec, Backoff: bo, Stale: st}).Run(t.Context(), cfg)
		if err := rec.Flush(t.Context(), en); err != nil {
			t.Fatal(err)
		}
		if err := st.Save(); err != nil {
			t.Fatal(err)
		}
	}

	// Fails at 0m, backed off at 5m, fails at 10m, backed off at 15m/20m/25m, fails at 30m:
	// at 30m elapsed == 30m (not > stale_after), so still no stale event.
	for m := 0; m <= 30; m += 5 {
		tick(m)
	}
	if slices.ContainsFunc(en.day.Items, func(it worklog.Item) bool { return strings.HasPrefix(it.ID, "bosun-stale-") }) {
		t.Fatalf("at 30m: premature stale event %+v", en.day.Items)
	}
	// At 35m (backed off, not retried): elapsed is 35m > 30m, so the stale event opens with since 09:00 UTC.
	tick(35)
	var staleItem worklog.Item
	for _, it := range en.day.Items {
		if it.ID == staleID {
			staleItem = it
		}
	}
	if staleItem.ID == "" || !strings.Contains(staleItem.Title, "since 2026-12-24 09:00 UTC: its dispatch failed") {
		t.Fatalf("at 35m: want %s since 09:00 UTC, got %+v", staleID, en.day.Items)
	}
}

// TestFailedPickTakesItsSlotInPassWithBackoff: within the pass where dispatches fail, each failure
// still takes its slot even with backoff enabled, and the next tick moves on to the remaining issues.
func TestFailedPickTakesItsSlotInPassWithBackoff(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 24, 9, 0, 0, 0, time.UTC)
	bo := openBackoff(t, time.Hour, &now)
	gh := trackertest.New(t)
	fails := map[string]error{}
	for i := 1; i <= 5; i++ {
		gh.Add(ready("o/r", i))
		fails[recordID("o/r#"+string(rune('0'+i)))] = errors.New("boom")
	}
	n := &notes{failDisp: fails}
	cfg := ghCfg(2, "o/r")
	err := (Pass{Notes: n, GitHub: gh, Out: &strings.Builder{}, Backoff: bo}).Run(t.Context(), cfg)
	if err == nil || strings.Count(err.Error(), "boom") != 2 {
		t.Fatalf("tick 0: err = %v, want 2 failures", err)
	}
	now = now.Add(5 * time.Minute)
	err = (Pass{Notes: n, GitHub: gh, Out: &strings.Builder{}, Backoff: bo}).Run(t.Context(), cfg)
	if err == nil || strings.Count(err.Error(), "boom") != 2 || !strings.Contains(err.Error(), "o/r#3") || !strings.Contains(err.Error(), "o/r#4") {
		t.Fatalf("tick 1: err = %v, want #3 and #4 tried while #1 and #2 are backed off", err)
	}
}

// TestBackedOffMemberDoesNotHoldIndependentSiblings: a backed-off issue is left out of grouping,
// so independent siblings under the same parent still group and start while a dependent issue waits
// on the backed-off issue as an open blocker.
func TestBackedOffMemberDoesNotHoldIndependentSiblings(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 24, 9, 0, 0, 0, time.UTC)
	bo := openBackoff(t, time.Hour, &now)
	bo.FailWith(pickKey("o/a", ready("o/a", 1).Ref), "no machine has gpu")

	gh := trackertest.New(t)
	gh.Add(under(ready("o/a", 1), "o/a", 90))                                             // backed off
	gh.Add(under(ready("o/a", 2), "o/a", 90))                                             // independent sibling
	gh.Add(under(ready("o/a", 3), "o/a", 90))                                             // independent sibling -> batches with #2
	gh.Add(blockedBy(under(ready("o/a", 4), "o/a", 90), blocker("o/a", 1, tracker.Open))) // depends on #1 -> waits

	n := &notes{}
	var out strings.Builder
	if err := (Pass{Notes: n, GitHub: gh, Out: &out, Backoff: bo}).Run(t.Context(), ghCfg(2, "o/a")); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got := dispatched(n); !slices.Equal(got, []string{"dispatch bosun-batch-a-2 fresh"}) {
		t.Fatalf("dispatched %q, want batch of #2 and #3", got)
	}
	if !strings.Contains(out.String(), "dispatch: o/a#1: backed off until 2026-12-24T09:10:00Z\n") {
		t.Errorf("out %q, want backed-off line for #1", out.String())
	}
	if !strings.Contains(out.String(), "dispatch: o/a#4 waits on o/a#1\n") {
		t.Errorf("out %q, want wait line for #4 on #1", out.String())
	}
}

// TestPrunesPickBackoffWhenNoLongerReadyOrClaimed: a pick entry is pruned once the project is
// fully listed and the issue is gone from the ready list or started by hand, closing the project's
// error event and resetting any future failure to the initial interval; a failed listing or a cap
// does not prune it.
func TestPrunesPickBackoffWhenNoLongerReadyOrClaimed(t *testing.T) {
	t.Parallel()
	start := time.Date(2026, 12, 24, 9, 0, 0, 0, time.UTC)
	now := start
	bo := openBackoff(t, time.Hour, &now)

	gh := trackertest.New(t)
	gh.Add(ready("o/a", 1))
	en := &eventNotes{notes: &notes{
		failDisp: map[string]error{"a-1": errors.New("boom")},
		closed:   map[string]worklog.Item{},
	}}
	cfg := ghCfg(2, "o/a")

	run := func(trk *trackertest.Fake) error {
		t.Helper()
		rec := events.New(nil)
		err := (Pass{Notes: en, GitHub: trk, Out: &strings.Builder{}, Events: rec, Backoff: bo}).Run(t.Context(), cfg)
		if ferr := rec.Flush(t.Context(), en); ferr != nil {
			t.Fatal(ferr)
		}
		return err
	}

	// Tick 0: #1 fails -> backed off (10m) and error event opens.
	if err := run(gh); err == nil {
		t.Fatal("want failure at t=0m")
	}

	// Tick at 5m: listing fails -> not pruned, error stays open.
	ghFail := trackertest.New(t)
	ghFail.FailReady("o/a", errors.New("network"))
	now = start.Add(5 * time.Minute)
	if err := run(ghFail); err == nil {
		t.Fatal("want listing error")
	}
	if _, ok := bo.Failure(pickRepoPrefix("o/a")); !ok {
		t.Fatal("failed listing must not prune pick backoff")
	}

	// Tick at 6m: #1 is closed / relabelled (not in ready list) -> pruned and error closes.
	now = start.Add(6 * time.Minute)
	if err := run(trackertest.New(t)); err != nil {
		t.Fatalf("t=6m: %v", err)
	}
	if _, ok := bo.Failure(pickRepoPrefix("o/a")); ok {
		t.Fatal("closed/relabelled issue must be pruned")
	}
	if slices.ContainsFunc(en.day.Items, func(it worklog.Item) bool { return strings.HasPrefix(it.ID, "bosun-error-") }) {
		t.Fatalf("error event stayed open after pruning: %+v", en.day.Items)
	}

	// #1 becomes ready again and fails: its interval starts fresh at 10m (not doubled 20m).
	now = start.Add(7 * time.Minute)
	if err := run(gh); err == nil {
		t.Fatal("want failure at t=7m")
	}
	if next, ok := bo.WaitUntil(pickKey("o/a", ready("o/a", 1).Ref)); !ok || !next.Equal(now.Add(10*time.Minute)) {
		t.Fatalf("after re-adding #1: WaitUntil = (%v, %v), want %v", next, ok, now.Add(10*time.Minute))
	}

	// Tick at 8m: #1 is started by hand (IN_PROGRESS in day) -> pruned and error closes.
	now = start.Add(8 * time.Minute)
	en.day.Items = append(en.day.Items, worklog.Item{
		Repo: "o/a", Kind: vocab.KindIssue, ID: "a-1", State: vocab.InProgress, Ref: "o/a#1",
		Dispatch: &vocab.Marker{Ws: "/w/a-1"}, Phase: vocab.PhaseWorking,
	})
	if err := run(gh); err != nil {
		t.Fatalf("t=8m: %v", err)
	}
	if _, ok := bo.Failure(pickRepoPrefix("o/a")); ok {
		t.Fatal("issue started by hand must be pruned")
	}
	if slices.ContainsFunc(en.day.Items, func(it worklog.Item) bool { return strings.HasPrefix(it.ID, "bosun-error-") }) {
		t.Fatalf("error event stayed open after hand start: %+v", en.day.Items)
	}
}

// TestDueRetryRanksAfterUntriedIssues: a due retry (single issue or batch) ranks behind untried
// candidates even when the retried project is an objective, in the profile, or higher weight,
// bounding starvation for project-wide refusals (and even when backoff max equals the tick).
func TestDueRetryRanksAfterUntriedIssues(t *testing.T) {
	t.Parallel()
	start := time.Date(2026, 12, 24, 9, 0, 0, 0, time.UTC)
	now := start
	bo := openBackoff(t, time.Hour, &now)

	gh := trackertest.New(t)
	gh.Add(ready("o/a", 1))
	gh.Add(ready("o/b", 1))
	cfg := ghCfg(1, "o/a", "o/b")
	cfg.Projects["o/a"].Dispatch.Weight = 10
	profile := worklog.Profile{Name: "focus", Projects: []string{"o/a"}}
	n := &notes{
		day:      worklog.Day{Objectives: []worklog.Objective{{Text: "ship o/a#1", State: vocab.Todo}}},
		failDisp: map[string]error{"a-1": errors.New("identity unsandboxed")},
	}

	// Tick 0: o/a#1 fails and enters backoff (10m).
	if err := (Pass{Notes: n, GitHub: gh, Out: &strings.Builder{}, Backoff: bo, Profile: profile}).Run(t.Context(), cfg); err == nil {
		t.Fatal("t=0m: want failure for o/a#1")
	}

	// Tick at 10m: o/a#1 is due again, yet untried o/b#1 (lower weight, outside profile, not an
	// objective) takes the single slot instead of o/a#1 starving it.
	now = start.Add(10 * time.Minute)
	n.log = nil
	if err := (Pass{Notes: n, GitHub: gh, Out: &strings.Builder{}, Backoff: bo, Profile: profile}).Run(t.Context(), cfg); err != nil {
		t.Fatalf("t=10m: unexpected error: %v", err)
	}
	if got := dispatched(n); !slices.Equal(got, []string{"dispatch b-1 fresh"}) {
		t.Fatalf("t=10m: dispatched %q, want untried b-1 before due retry a-1", got)
	}

	// Once o/b#1 is in review (no untried work left), o/a#1 is retried on the next tick.
	n.day.Items = append(n.day.Items, worklog.Item{Repo: "o/b", Kind: vocab.KindIssue, ID: "b-1", State: vocab.InReview, Ref: "o/b#1"})
	n.failDisp = nil
	n.log = nil
	if err := (Pass{Notes: n, GitHub: gh, Out: &strings.Builder{}, Backoff: bo, Profile: profile}).Run(t.Context(), cfg); err != nil {
		t.Fatalf("t=10m retry: unexpected error: %v", err)
	}
	if got := dispatched(n); !slices.Equal(got, []string{"dispatch a-1 fresh"}) {
		t.Fatalf("t=10m retry: dispatched %q, want a-1 retried once no untried work remains", got)
	}

	// Batch retry also ranks after untried issues, even with backoff max == tick.
	noBackoff := openBackoff(t, 5*time.Minute, &now)
	ghBatch := trackertest.New(t)
	ghBatch.Add(under(ready("o/a", 1), "o/a", 90))
	ghBatch.Add(under(ready("o/a", 2), "o/a", 90))
	ghBatch.Add(ready("o/b", 2))
	nb := &notes{failDisp: map[string]error{"bosun-batch-a-1": errors.New("identity unsandboxed")}}
	if err := (Pass{Notes: nb, GitHub: ghBatch, Out: &strings.Builder{}, Backoff: noBackoff}).Run(t.Context(), cfg); err == nil {
		t.Fatal("batch t=0: want failure")
	}
	now = now.Add(5 * time.Minute)
	nb.log = nil
	if err := (Pass{Notes: nb, GitHub: ghBatch, Out: &strings.Builder{}, Backoff: noBackoff}).Run(t.Context(), cfg); err != nil {
		t.Fatalf("batch t=5m: unexpected error: %v", err)
	}
	if got := dispatched(nb); !slices.Equal(got, []string{"dispatch b-2 fresh"}) {
		t.Fatalf("batch t=5m: dispatched %q, want untried b-2 before due batch retry", got)
	}
}

// TestRitualsErrPreservesPickErrorEvent: when the rituals cannot be checked, a clean merge pass in
// the same tick must not close the project's open pick error event (which would make the next tick
// open a -again-2 record).
func TestRitualsErrPreservesPickErrorEvent(t *testing.T) {
	t.Parallel()
	start := time.Date(2026, 12, 24, 9, 0, 0, 0, time.UTC)
	now := start
	bo := openBackoff(t, time.Hour, &now)

	gh := trackertest.New(t)
	gh.Add(ready("o/a", 1))
	en := &eventNotes{notes: &notes{
		failDisp: map[string]error{"a-1": errors.New("no machine has gpu")},
		closed:   map[string]worklog.Item{},
	}}
	cfg := ghCfg(1, "o/a")

	runTick := func(min int, ritualsErr error) error {
		t.Helper()
		now = start.Add(time.Duration(min) * time.Minute)
		rec := events.New(nil)
		// Simulate a clean auto-merge pass clearing Error for o/a before dispatch runs.
		rec.Clear(events.Error, "o/a")
		err := (Pass{Notes: en, GitHub: gh, Out: &strings.Builder{}, Events: rec, Backoff: bo, RitualsErr: ritualsErr}).Run(t.Context(), cfg)
		if ferr := rec.Flush(t.Context(), en); ferr != nil {
			t.Fatal(ferr)
		}
		return err
	}

	// Tick 0: o/a#1 fails -> bosun-error-o-a opens.
	if err := runTick(0, nil); err == nil {
		t.Fatal("t=0m: want pick failure")
	}
	// Tick 1 (5m): RitualsErr returns early; bosun-error-o-a must stay open despite merge's Clear.
	if err := runTick(5, errors.New("worklog rituals failed")); err == nil {
		t.Fatal("t=5m: want rituals error")
	}
	// Tick 2 (6m): normal backed-off tick -> same record id, no -again-2.
	if err := runTick(6, nil); err != nil {
		t.Fatalf("t=6m: unexpected error: %v", err)
	}
	var ids []string
	for _, it := range en.day.Items {
		if strings.HasPrefix(it.ID, "bosun-error-") {
			ids = append(ids, it.ID)
		}
	}
	if !slices.Equal(ids, []string{"bosun-error-o-a"}) {
		t.Fatalf("open error ids = %v, want [bosun-error-o-a]", ids)
	}
}

// TestPrunesPickBackoffForRemovedOrSwitchedOffProjects: pick entries of a project switched off or
// removed from dispatch are pruned at the start of Run (leaving other projects and non-pick keys
// alone), so switching the project back on neither raises the old error on a capped tick nor
// continues the old doubled interval on a new failure.
func TestPrunesPickBackoffForRemovedOrSwitchedOffProjects(t *testing.T) {
	t.Parallel()
	start := time.Date(2026, 12, 24, 9, 0, 0, 0, time.UTC)
	now := start
	bo := openBackoff(t, time.Hour, &now)
	bo.Observe("merge o/a pr-1", "fp")

	gh := trackertest.New(t)
	gh.Add(ready("o/a", 1))
	gh.Add(ready("o/b", 1))
	en := &eventNotes{notes: &notes{
		failDisp: map[string]error{"a-1": errors.New("old boom"), "b-1": errors.New("b boom")},
		closed:   map[string]worklog.Item{},
	}}

	// Tick 0: both o/a#1 and o/b#1 fail (10m wait each).
	if err := (Pass{Notes: en, GitHub: gh, Out: &strings.Builder{}, Backoff: bo}).Run(t.Context(), ghCfg(2, "o/a", "o/b")); err == nil {
		t.Fatal("t=0m: want failures")
	}

	// Switch o/a off (only o/b stays in cfg): o/a's pick key is pruned; o/b's and merge's stay.
	now = start.Add(5 * time.Minute)
	if err := (Pass{Notes: en, GitHub: gh, Out: &strings.Builder{}, Backoff: bo, Off: []string{"o/a"}}).Run(t.Context(), ghCfg(2, "o/b")); err != nil {
		t.Fatalf("t=5m: unexpected error: %v", err)
	}
	if bo.Has(pickKey("o/a", ready("o/a", 1).Ref)) {
		t.Fatal("o/a pick entry was not pruned when switched off")
	}
	if !bo.Has(pickKey("o/b", ready("o/b", 1).Ref)) {
		t.Fatal("active project o/b pick entry was pruned")
	}
	if !bo.Has("merge o/a pr-1") {
		t.Fatal("non-pick key was pruned")
	}

	// Switch o/a back on while capped: must not raise the old error.
	en.day.Items = []worklog.Item{{
		Repo: "o/b", Kind: vocab.KindIssue, ID: "b-run", State: vocab.InProgress, Ref: "o/b#9",
		Dispatch: &vocab.Marker{Ws: "/w/b-run"}, Phase: vocab.PhaseWorking,
	}}
	rec := events.New(nil)
	if err := (Pass{Notes: en, GitHub: gh, Out: &strings.Builder{}, Events: rec, Backoff: bo}).Run(t.Context(), ghCfg(1, "o/a")); err != nil {
		t.Fatalf("t=5m capped: %v", err)
	}
	if err := rec.Flush(t.Context(), en); err != nil {
		t.Fatal(err)
	}
	if slices.ContainsFunc(en.day.Items, func(it worklog.Item) bool { return strings.HasPrefix(it.ID, "bosun-error-") }) {
		t.Fatalf("re-enabled capped project raised stale error: %+v", en.day.Items)
	}

	// A new failure on o/a#1 starts fresh at 2*tick (10m), not doubled 20m.
	en.day.Items = nil
	if err := (Pass{Notes: en, GitHub: gh, Out: &strings.Builder{}, Backoff: bo}).Run(t.Context(), ghCfg(1, "o/a")); err == nil {
		t.Fatal("want fresh failure for o/a#1")
	}
	if next, ok := bo.WaitUntil(pickKey("o/a", ready("o/a", 1).Ref)); !ok || !next.Equal(now.Add(10*time.Minute)) {
		t.Fatalf("WaitUntil = (%v, %v), want %v (fresh 10m interval)", next, ok, now.Add(10*time.Minute))
	}

	// Switching every dispatch project off (empty cfg, Off only) also prunes remaining pick entries.
	if err := (Pass{Notes: en, GitHub: gh, Out: &strings.Builder{}, Backoff: bo, Off: []string{"o/a", "o/b"}}).Run(t.Context(), ghCfg(1)); err != nil {
		t.Fatalf("all off: %v", err)
	}
	if bo.Has(pickKey("o/a", ready("o/a", 1).Ref)) || bo.Has(pickKey("o/b", ready("o/b", 1).Ref)) {
		t.Fatal("pick entries remained after all projects switched off")
	}
	if !bo.Has("merge o/a pr-1") {
		t.Fatal("non-pick key was pruned when all projects switched off")
	}
}
