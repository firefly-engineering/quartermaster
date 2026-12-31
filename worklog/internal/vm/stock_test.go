package vm

import (
	"os"
	"strings"
	"testing"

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

// Another template serves until the current one is there only while bosun prepares, and only when its guests are
// reached with the key and the user of today.
func TestServing(t *testing.T) {
	t.Parallel()
	f := newFixture(t, nil)
	f.vm.cfg.Prepare.Auto = true
	f.build(t, "o/r")
	s, err := Look(t.Context(), f.vm.at)
	if err != nil {
		t.Fatal(err)
	}
	if _, ready, err := f.vm.Image(t.Context(), s, "o/r"); !ready || err != nil {
		t.Fatal(ready, err)
	}
	f.Edit(func(s *vmtest.State) { s.Lock = "lock 2" })
	serves := func(want bool) {
		t.Helper()
		if _, _, err := f.vm.templateReady(t.Context(), "o/r"); (err == nil) != want {
			t.Errorf("served %v, want %v: %v", err == nil, want, err)
		}
	}
	serves(true)
	if _, _, err := f.vm.templateReady(t.Context(), "o/other"); err == nil {
		t.Error("another project's template served")
	}
	f.vm.cfg.Prepare.Auto = false
	serves(false)
	f.vm.cfg.Prepare.Auto = true
	if err := os.WriteFile(f.vm.publicKey(), []byte("ssh-ed25519 BBBB\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	serves(false)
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
