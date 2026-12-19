package dispatch

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/firefly-engineering/quartermaster/bosun/internal/automerge"
	"github.com/firefly-engineering/quartermaster/bosun/internal/backoff"
	"github.com/firefly-engineering/quartermaster/bosun/internal/worklog"
	"github.com/firefly-engineering/quartermaster/internal/tracker/trackertest"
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
