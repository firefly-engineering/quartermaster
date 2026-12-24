package breaker

import (
	"path/filepath"
	"testing"
)

// Once the event is closed one triage is tried, whatever was still running before.
func TestRetryTriesOne(t *testing.T) {
	t.Parallel()
	p := Project{Stalls: Limit, Event: 1, Running: []Triage{{ID: "old"}}}
	p.Retry()
	if p.Holds() {
		t.Fatal("holds before the probe")
	}
	p.Start(Triage{ID: "probe"})
	if !p.Holds() {
		t.Fatal("does not hold while the probe runs")
	}
	p.End("probe", true)
	if p.Holds() || p.Stalls != 1 {
		t.Fatalf("%+v", p)
	}
}

// Stalls counted hold the project even when its event could not be raised yet.
func TestStallsHoldAndSurviveASave(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), File)
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	s.Project("o/r").End("a", true)
	s.Project("o/r").End("b", true)
	if err := s.Save(); err != nil {
		t.Fatal(err)
	}
	back, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if !back.Project("o/r").Holds() {
		t.Fatalf("%+v", back.Project("o/r"))
	}
}
