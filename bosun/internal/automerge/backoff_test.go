package automerge

import (
	"bytes"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/firefly-engineering/quartermaster/bosun/internal/backoff"
)

const stackChecks = "repos/o/r/commits/sha2/check-runs?per_page=100"

// TestPassBacksOffAHeldStack ticks every 5 minutes with a fake clock over a stack held on a
// pending check: its PRs are read at gaps of 5, 10, 20, 40, 80 minutes, then every 120, and a
// check turning green is a change that the next due read finds, and merges on.
func TestPassBacksOffAHeldStack(t *testing.T) {
	t.Parallel()
	start := time.Date(2026, 1, 1, 9, 0, 0, 0, time.UTC)
	now := start
	store, err := backoff.Open(t.TempDir()+"/"+backoff.File, 5*time.Minute, 2*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	store.Now = func() time.Time { return now }
	resp := stackResp()
	resp[stackChecks] = `{"check_runs":[{"name":"ci","status":"in_progress"}]}`
	f := &fakeGH{resp: resp, polls: []string{"merged"}}
	n := note("issue-1", "issue-2")
	var reads []int
	tick := func(min int) {
		t.Helper()
		now = start.Add(time.Duration(min) * time.Minute)
		before := len(f.calls)
		p := newPass(f, n, &bytes.Buffer{})
		p.Backoff = store
		if err := p.Run(t.Context(), projects()); err != nil {
			t.Fatal(err)
		}
		if slices.ContainsFunc(f.calls[before:], func(c string) bool { return strings.HasSuffix(c, stackChecks) }) {
			reads = append(reads, min)
		}
	}
	for m := 0; m <= 280; m += 5 {
		tick(m)
	}
	if want := []int{0, 5, 15, 35, 75, 155, 275}; !slices.Equal(reads, want) {
		t.Fatalf("stack read at %v, want %v", reads, want)
	}
	if f.merged() {
		t.Fatal("a held stack was merged")
	}
	resp[stackChecks] = `{"check_runs":[{"name":"ci","status":"completed","conclusion":"success"}]}`
	reads = nil
	for m := 285; m <= 395; m += 5 {
		tick(m)
	}
	if want := []int{395}; !slices.Equal(reads, want) || !f.merged() {
		t.Fatalf("stack read at %v, merged %v, want a read at 395 that merges", reads, f.merged())
	}
}

// TestPassDropsStacksNoLongerWatched: a stack that is gone, or whose project lost its policy,
// takes its state with it.
func TestPassDropsStacksNoLongerWatched(t *testing.T) {
	t.Parallel()
	store, err := backoff.Open(t.TempDir()+"/"+backoff.File, 5*time.Minute, 2*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"merge o/r #1, #2", "merge o/r #9", "merge o/gone #1", "unblock o/r ^x"} {
		store.Observe(k, "x")
	}
	resp := stackResp()
	resp[stackChecks] = `{"check_runs":[{"name":"ci","status":"in_progress"}]}`
	p := newPass(&fakeGH{resp: resp}, note("issue-1", "issue-2"), &bytes.Buffer{})
	p.Backoff = store
	if err := p.Run(t.Context(), projects()); err != nil {
		t.Fatal(err)
	}
	for k, wantDue := range map[string]bool{"merge o/r #1, #2": false, "merge o/r #9": true, "merge o/gone #1": true, "unblock o/r ^x": false} {
		if store.Due(k) != wantDue {
			t.Errorf("Due(%q) = %v, want %v", k, !wantDue, wantDue)
		}
	}
}
