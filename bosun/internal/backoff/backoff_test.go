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
