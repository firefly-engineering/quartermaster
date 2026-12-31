package vm

import (
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/firefly-engineering/quartermaster/worklog/internal/environment"
	"github.com/firefly-engineering/quartermaster/worklog/internal/vm/vmtest"
)

// While bosun prepares, a base that is not there is told of and holds nothing; with that off it fails the preflight.
func TestPreflightBase(t *testing.T) {
	t.Parallel()
	f := newFixture(t, nil)
	for _, auto := range []bool{true, false} {
		f.vm.cfg.Prepare.Auto = auto
		r := f.vm.Preflight(t.Context(), testHarness)[0]
		said, not := r.Failures, r.Warnings
		if auto {
			said, not = not, said
		}
		if len(not) != 0 || len(said) != 1 || !strings.Contains(said[0], "is not installed") || strings.Contains(said[0], "bosun") != auto {
			t.Errorf("auto %v: %+v", auto, r)
		}
	}
}

// A template of another flake.lock starts no run, with bosun preparing as without, so the run is refused and has the new one made.
func TestOutdatedTemplate(t *testing.T) {
	t.Parallel()
	f := newFixture(t, nil)
	f.build(t, "o/r")
	f.Edit(func(s *vmtest.State) { s.Lock = "lock 2" })
	for _, auto := range []bool{true, false} {
		f.vm.cfg.Prepare.Auto = auto
		var unready *environment.NotReadyError
		if _, _, err := f.vm.templateReady(t.Context(), "o/r"); !errors.As(err, &unready) {
			t.Errorf("auto %v: err %v, want a refusal", auto, err)
		}
	}
	s, err := Look(t.Context(), f.vm.at)
	if err != nil {
		t.Fatal(err)
	}
	if last := s.Last("o/r"); !s.Of(last, "o/r") || s.Last("o/other") != "" {
		t.Errorf("the last is %q, and %q of a project with none", last, s.Last("o/other"))
	}
}

// Last orders templates by their image record's sequence number (even across kins or with equal file times),
// falling back to the programs file's modification time for unnumbered or recordless templates.
func TestStockLastOrder(t *testing.T) {
	t.Parallel()
	f := newFixture(t, nil)
	f.build(t, "o/r")
	_, first := f.current(t)

	// Another kin so the first template is kept without needing a guest, and is no start for the second.
	f.vm.env.DiskGB = 120
	f.redefine("two")
	f.Edit(func(s *vmtest.State) { s.Lock = "lock 2" })
	f.build(t, "o/r")
	_, second := f.current(t)

	early := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	late := early.Add(time.Hour)
	for _, path := range []string{
		f.vm.programs(first.Name), f.vm.record(first.Name),
		f.vm.programs(second.Name), f.vm.record(second.Name),
	} {
		if err := os.Chtimes(path, early, early); err != nil {
			t.Fatal(err)
		}
	}
	s, err := Look(t.Context(), f.vm.at)
	if err != nil {
		t.Fatal(err)
	}
	if got := s.Last("o/r"); got != second.Name {
		t.Fatalf("Last with equal times = %q, want %q", got, second.Name)
	}

	// Unnumbered / recordless templates fall back to their programs file's modification time.
	if err := os.Remove(f.vm.record(first.Name)); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f.vm.record(second.Name), []byte(`{"Kin":"x","Steps":1}`), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		firstAt, secondAt time.Time
		want              string
	}{
		{early, late, second.Name},
		{late, early, first.Name},
	} {
		if err := os.Chtimes(f.vm.programs(first.Name), tc.firstAt, tc.firstAt); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(f.vm.programs(second.Name), tc.secondAt, tc.secondAt); err != nil {
			t.Fatal(err)
		}
		if got := s.Last("o/r"); got != tc.want {
			t.Fatalf("Last unnumbered = %q, want %q", got, tc.want)
		}
	}

	// A numbered template ranks above unnumbered ones even with an earlier programs file time.
	f.Edit(func(s *vmtest.State) { s.Lock = "lock 3" })
	if err := f.vm.Make(t.Context(), "o/r", func(string) {}); err != nil {
		t.Fatal(err)
	}
	_, third := f.current(t)
	if err := os.Chtimes(f.vm.programs(third.Name), early, early); err != nil {
		t.Fatal(err)
	}
	later := late.Add(time.Hour)
	for _, name := range []string{first.Name, second.Name} {
		if err := os.Chtimes(f.vm.programs(name), later, later); err != nil {
			t.Fatal(err)
		}
	}
	s, err = Look(t.Context(), f.vm.at)
	if err != nil {
		t.Fatal(err)
	}
	if got := s.Last("o/r"); got != third.Name {
		t.Errorf("Last with numbered and unnumbered = %q, want %q", got, third.Name)
	}
}

// Remove refuses what is no image of the worklog's, and leaves one that is in use or being made.
func TestStockRemove(t *testing.T) {
	t.Parallel()
	f := newFixture(t, nil)
	f.build(t, "o/r")
	if _, err := f.vm.StartGuest(t.Context(), "o/r", "issue-1"); err != nil {
		t.Fatal(err)
	}
	s, err := Look(t.Context(), f.vm.at)
	if err != nil || len(s.Images()) != 2 {
		t.Fatal(s.Images(), err)
	}
	for _, name := range append(f.ours(guestPrefix), foreign...) {
		if removed, err := s.Remove(t.Context(), name); removed || err == nil {
			t.Errorf("%s: removed %v, err %v", name, removed, err)
		}
	}
	remove := func(want bool) {
		t.Helper()
		for _, name := range s.Images() {
			if removed, err := s.Remove(t.Context(), name); removed != want || err != nil {
				t.Errorf("%s: removed %v, err %v", name, removed, err)
			}
		}
	}
	remove(false)
	if _, err := f.vm.StopGuest(t.Context(), "o/r", "issue-1"); err != nil {
		t.Fatal(err)
	}
	var held []func()
	for _, name := range s.Images() {
		release, err := f.vm.tryLock(name)
		if err != nil {
			t.Fatal(err)
		}
		held = append(held, release)
	}
	remove(false)
	for _, release := range held {
		release()
	}
	remove(true)
	remove(false) // there is none
	f.untouched(t)
}
