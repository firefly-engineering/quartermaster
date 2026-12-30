package backoff

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

type clock struct{ t time.Time }

func (c *clock) now() time.Time { return c.t }

func open(t *testing.T, c *clock) *Store {
	t.Helper()
	s, err := Open(filepath.Join(t.TempDir(), File), 5*time.Minute, 2*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	s.Now = c.now
	return s
}

// readTimes ticks every 5 minutes for hours and returns the minutes at which key is read, the
// ref reading fp each time.
func readTimes(s *Store, c *clock, key string, fp func(min int) string, hours int) []int {
	var got []int
	start := c.t
	for m := 0; m <= hours*60; m += 5 {
		c.t = start.Add(time.Duration(m) * time.Minute)
		if s.Due(key) {
			got = append(got, m)
			s.Observe(key, fp(m))
		}
	}
	return got
}

func TestUnchangedBacksOffToTheCap(t *testing.T) {
	t.Parallel()
	c := &clock{time.Date(2026, 1, 1, 9, 0, 0, 0, time.UTC)}
	s := open(t, c)
	got := readTimes(s, c, "k", func(int) string { return "same" }, 10)
	want := []int{0, 5, 15, 35, 75, 155, 275, 395, 515}
	if !equal(got, want) {
		t.Fatalf("reads at %v, want %v (gaps 5, 10, 20, 40, 80, then the 120 cap)", got, want)
	}
}

func TestChangeResetsTheInterval(t *testing.T) {
	t.Parallel()
	c := &clock{time.Date(2026, 1, 1, 9, 0, 0, 0, time.UTC)}
	s := open(t, c)
	// A new comment shows up at minute 75.
	got := readTimes(s, c, "k", func(m int) string {
		if m >= 75 {
			return "with a comment"
		}
		return "same"
	}, 5)
	want := []int{0, 5, 15, 35, 75, 80, 90, 110, 150, 230}
	if !equal(got, want) {
		t.Fatalf("reads at %v, want %v", got, want)
	}
}

func TestTickJitterStillReads(t *testing.T) {
	t.Parallel()
	c := &clock{time.Date(2026, 1, 1, 9, 0, 0, 0, time.UTC)}
	s := open(t, c)
	s.Observe("k", "a")
	c.t = c.t.Add(5*time.Minute - 20*time.Second)
	if !s.Due("k") {
		t.Fatal("a tick 20s short of the time is not due")
	}
	c.t = c.t.Add(-3 * time.Minute)
	if s.Due("k") {
		t.Fatal("a tick 3m20s early is due")
	}
}

func TestPruneForgetAndSave(t *testing.T) {
	t.Parallel()
	c := &clock{time.Date(2026, 1, 1, 9, 0, 0, 0, time.UTC)}
	s := open(t, c)
	for _, k := range []string{"keep", "drop", "forget"} {
		s.Observe(k, "x")
	}
	s.Prune(func(k string) bool { return k != "drop" })
	s.Forget("forget")
	if err := s.Save(); err != nil {
		t.Fatal(err)
	}
	back, err := Open(s.path, 5*time.Minute, 2*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	back.Now = c.now
	if back.Due("keep") || !back.Due("drop") || !back.Due("forget") {
		t.Fatalf("after a round trip: keep due=%v drop due=%v forget due=%v, want false true true", back.Due("keep"), back.Due("drop"), back.Due("forget"))
	}
}

func TestCorruptFileIsEmpty(t *testing.T) {
	t.Parallel()
	p := filepath.Join(t.TempDir(), File)
	if err := os.WriteFile(p, []byte("{not json"), 0o644); err != nil {
		t.Fatal(err)
	}
	s, err := Open(p, time.Minute, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if !s.Due("k") {
		t.Fatal("an empty state has nothing to wait for")
	}
}

func TestNilStoreNeverBacksOff(t *testing.T) {
	t.Parallel()
	var s *Store
	s.Observe("k", "a")
	s.Forget("k")
	s.Prune(func(string) bool { return false })
	if !s.Due("k") || s.Save() != nil {
		t.Fatal("a nil store must be inert")
	}
}

func TestFingerprint(t *testing.T) {
	t.Parallel()
	if Fingerprint("ab", "c") == Fingerprint("a", "bc") {
		t.Fatal("part boundaries are lost")
	}
	if a, b := Fingerprint("a", "b"), Fingerprint("a", "b"); a != b {
		t.Fatal("not deterministic")
	}
}

func equal(a, b []int) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// TestActive: while active every ref is due and an unchanged one keeps its schedule, which
// resumes afterwards; a changed one resets and is reported.
func TestActive(t *testing.T) {
	t.Parallel()
	s, err := Open(filepath.Join(t.TempDir(), File), 5*time.Minute, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	s.Now = func() time.Time { return now }
	s.Observe("k", "a")
	s.Observe("k", "a") // next check in 10 minutes
	before := s.entries["k"]
	if s.Due("k") || s.Changed() {
		t.Fatalf("Due = %v, Changed = %v after two equal checks", s.Due("k"), s.Changed())
	}
	s.Active = true
	if !s.Due("k") {
		t.Error("not due while active")
	}
	s.Observe("k", "a")
	if s.entries["k"] != before || s.Changed() {
		t.Errorf("an unchanged check while active left %+v, want %+v", s.entries["k"], before)
	}
	s.Active = false
	if s.Due("k") {
		t.Error("due once idle again")
	}
	s.Observe("k", "b")
	if !s.Changed() || s.entries["k"].Interval != 5*time.Minute {
		t.Errorf("a changed check: Changed = %v, %+v", s.Changed(), s.entries["k"])
	}
}

func TestFailWithWaitUntilAndFailure(t *testing.T) {
	t.Parallel()
	var nilStore *Store
	if _, ok := nilStore.WaitUntil("pick o/a o/a#1"); ok {
		t.Fatal("a nil store must not wait")
	}
	if _, ok := nilStore.Failure("pick "); ok {
		t.Fatal("a nil store must have no failure")
	}
	if nilStore.Has("pick o/a o/a#1") {
		t.Fatal("a nil store must not have any entry")
	}
	c := &clock{time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)}
	s := open(t, c)
	s.FailWith("pick o/a o/a#2", "err2")
	s.FailWith("pick o/a o/a#1", "err1")
	s.Fail("pick o/c o/c#1")
	s.Active = true // Active does not shorten a failure wait
	wantNext := c.t.Add(10 * time.Minute)
	if next, ok := s.WaitUntil("pick o/a o/a#1"); !ok || !next.Equal(wantNext) {
		t.Fatalf("WaitUntil at 0m = (%v, %v), want (%v, true)", next, ok, wantNext)
	}
	if msg, ok := s.Failure("pick o/a "); !ok || msg != "err1" {
		t.Fatalf("Failure(o/a) = (%q, %v), want (err1, true)", msg, ok)
	}
	if _, ok := s.Failure("pick o/ab "); ok {
		t.Fatal("Failure matched prefix o/ab")
	}
	if msg, ok := s.Failure("pick o/c "); !ok || msg != "" {
		t.Fatalf("Failure(o/c) = (%q, %v), want (\"\", true)", msg, ok)
	}
	if !s.Has("pick o/a o/a#1") || s.Has("pick o/a o/a#10") || s.Has("pick o/a o/a#") {
		t.Fatal("Has must match exact keys only")
	}

	// Round-trip through disk preserves the recorded error.
	if err := s.Save(); err != nil {
		t.Fatal(err)
	}
	reloaded, err := Open(s.path, 5*time.Minute, 2*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	reloaded.Now = c.now
	if msg, ok := reloaded.Failure("pick o/a "); !ok || msg != "err1" {
		t.Fatalf("after reload: Failure(o/a) = (%q, %v), want (err1, true)", msg, ok)
	}

	// At 5m still waiting; at 10m WaitUntil ends, but Failure stays true until Forget.
	c.t = c.t.Add(5 * time.Minute)
	if !s.Waiting("pick o/a o/a#1") {
		t.Fatal("still waiting at 5m")
	}
	c.t = c.t.Add(5 * time.Minute)
	if s.Waiting("pick o/a o/a#1") {
		t.Fatal("expired at 10m")
	}
	if msg, ok := s.Failure("pick o/a "); !ok || msg != "err1" {
		t.Fatalf("expired entry must still report Failure: (%q, %v)", msg, ok)
	}
	if !s.Has("pick o/a o/a#1") {
		t.Fatal("expired entry must still report Has")
	}

	s.Forget("pick o/a o/a#1")
	if s.Has("pick o/a o/a#1") {
		t.Fatal("Has still true after forgetting #1")
	}
	if msg, ok := s.Failure("pick o/a "); !ok || msg != "err2" {
		t.Fatalf("after forgetting #1: Failure(o/a) = (%q, %v), want (err2, true)", msg, ok)
	}
	s.Forget("pick o/a o/a#2")
	if _, ok := s.Failure("pick o/a "); ok {
		t.Fatal("Failure still true after forgetting every key")
	}
}

func TestFailuresAndFailDistinct(t *testing.T) {
	t.Parallel()
	var nilStore *Store
	nilStore.FailDistinct("pick-project o/a", "o/a#1", "err")
	if nilStore.Failures("pick o/a o/a#1") != 0 {
		t.Fatal("nil store must report 0 failures")
	}

	c := &clock{time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)}
	s := open(t, c)
	s.Observe("watch o/a r-1", "fp")
	if got := s.Failures("watch o/a r-1"); got != 0 {
		t.Fatalf("Observe entry Failures = %d, want 0", got)
	}
	s.FailWith("pick o/a o/a#1", "err1")
	if got := s.Failures("pick o/a o/a#1"); got != 1 {
		t.Fatalf("after 1st FailWith: Failures = %d, want 1", got)
	}
	s.FailWith("pick o/a o/a#1", "err2")
	if got := s.Failures("pick o/a o/a#1"); got != 2 {
		t.Fatalf("after 2nd FailWith: Failures = %d, want 2", got)
	}
	// Legacy failure entry on disk without failures field still counts as 1 failure.
	s.entries["pick o/a o/a#legacy"] = entry{Interval: 10 * time.Minute, Next: c.t.Add(10 * time.Minute), Error: "old"}
	if got := s.Failures("pick o/a o/a#legacy"); got != 1 {
		t.Fatalf("legacy failure entry Failures = %d, want 1", got)
	}

	// FailDistinct: first failure and repeated failures of the same subject do not enter backoff.
	s.FailDistinct("pick-project o/a", "o/a#1", "boom")
	if s.Waiting("pick-project o/a") {
		t.Fatal("first failure must not put project in backoff")
	}
	s.FailDistinct("pick-project o/a", "o/a#1", "boom again")
	if s.Waiting("pick-project o/a") {
		t.Fatal("repeated failure of the same subject must not put project in backoff")
	}

	// Round-trip through disk preserves pending distinct-failure state without waiting.
	if err := s.Save(); err != nil {
		t.Fatal(err)
	}
	s, err := Open(s.path, 5*time.Minute, 2*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	s.Now = c.now
	if got := s.Failures("pick o/a o/a#1"); got != 2 {
		t.Fatalf("after reload: Failures = %d, want 2", got)
	}
	if s.Waiting("pick-project o/a") {
		t.Fatal("after reload: pending distinct failure must not wait")
	}

	// A second distinct subject triggers backoff (2*base = 10m), active or not.
	s.Active = true
	s.FailDistinct("pick-project o/a", "o/a#2", "boom 2")
	if next, ok := s.WaitUntil("pick-project o/a"); !ok || !next.Equal(c.t.Add(10*time.Minute)) {
		t.Fatalf("after 2nd distinct failure: WaitUntil = (%v, %v), want %v", next, ok, c.t.Add(10*time.Minute))
	}

	// Once due as a probe, any further failure (even on the same subject) doubles the wait to 20m.
	c.t = c.t.Add(10 * time.Minute)
	if s.Waiting("pick-project o/a") {
		t.Fatal("probe must be due at 10m")
	}
	s.FailDistinct("pick-project o/a", "o/a#2", "probe boom")
	if next, ok := s.WaitUntil("pick-project o/a"); !ok || !next.Equal(c.t.Add(20*time.Minute)) {
		t.Fatalf("after probe failure: WaitUntil = (%v, %v), want %v", next, ok, c.t.Add(20*time.Minute))
	}

	// Forget resets completely.
	s.Forget("pick-project o/a")
	if s.Waiting("pick-project o/a") || s.Has("pick-project o/a") {
		t.Fatal("Forget did not clear pick-project")
	}
}
