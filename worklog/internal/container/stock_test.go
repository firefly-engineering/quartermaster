package container

import (
	"context"
	"slices"
	"strings"
	"testing"
)

// What is there of any base and project is listed, and nothing that the worklog did not name, which is never removed.
func TestStock(t *testing.T) {
	t.Parallel()
	f := setup(t)
	if err := f.prepare(lock1); err != nil {
		t.Fatal(err)
	}
	other := *f
	other.Base = "path:/g#other"
	if err := other.prepare(lock1); err != nil {
		t.Fatal(err)
	}
	mine := []string{"web-data", "qm-container-mine", "qm-container-1111111111-x-2222222222-r"}
	for _, name := range mine {
		f.docker.Volume(name)
	}
	f.docker.Tag("sha256:mine", "qm-container-base:latest")
	got, err := Store{Machine: f.m}.Stock(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	volumes, bases := []string{f.Volume("o/r", lock1), other.Volume("o/r", lock1)}, []string{f.Tag(), other.Tag()}
	slices.Sort(volumes)
	slices.Sort(bases)
	if !slices.Equal(got.Volumes, volumes) || !slices.Equal(got.Bases, bases) {
		t.Errorf("%+v, want %q and %q", got, bases, volumes)
	}
	if !Of(volumes[0], "o/r") || Of(volumes[0], "o/s") {
		t.Errorf("%s is not told to be of o/r alone", volumes[0])
	}
	for _, name := range append(mine, "qm-container-base:latest", archived) {
		if err := f.Remove(t.Context(), name); err == nil {
			t.Errorf("%s is removed", name)
		}
	}
}

// A base has its Tag alone once it is made. One from before that has the name it was loaded with goes with it, so that its disk is freed; another base
// that has that name since keeps it. One that a container uses keeps the name it is found by.
func TestRemoveBase(t *testing.T) {
	t.Parallel()
	f := setup(t)
	say := func(string) {}
	if _, err := f.PrepareBase(t.Context(), say); err != nil {
		t.Fatal(err)
	}
	other := f.Store
	other.Base = "path:/g#other"
	f.docker.Image = "sha256:def"
	if _, err := other.PrepareBase(t.Context(), say); err != nil {
		t.Fatal(err)
	}
	both := []string{f.Tag(), other.Tag()}
	slices.Sort(both)
	if got := f.docker.Images(); !slices.Equal(got, both) {
		t.Errorf("images %q, want %q", got, both)
	}
	f.docker.Tag("sha256:def", archived)
	if err := f.Remove(t.Context(), f.Tag()); err != nil {
		t.Fatal(err)
	}
	if got := f.docker.Images(); !slices.Equal(got, []string{other.Tag(), archived}) {
		t.Errorf("images %q", got)
	}
	f.docker.Start("run", "ancestor=sha256:def")
	if used, err := f.InUse(t.Context(), other.Tag()); err != nil || !used {
		t.Errorf("in use %v, %v", used, err)
	}
	if err := f.Remove(t.Context(), other.Tag()); err == nil || !strings.Contains(err.Error(), "conflict") {
		t.Errorf("err %v", err)
	}
	if got := f.docker.Images(); !slices.Equal(got, []string{other.Tag()}) {
		t.Errorf("images %q, want the one in use to be found still", got)
	}
}

// A volume goes with its record, unless a container has it mounted.
func TestRemoveVolume(t *testing.T) {
	t.Parallel()
	f := setup(t)
	if err := f.prepare(lock1); err != nil {
		t.Fatal(err)
	}
	name := f.Volume("o/r", lock1)
	f.docker.Start("run", "volume="+name)
	if used, err := f.InUse(t.Context(), name); err != nil || !used {
		t.Errorf("in use %v, %v", used, err)
	}
	if err := f.Remove(t.Context(), name); err == nil || !f.ready(lock1) {
		t.Errorf("a mounted volume is gone: %v", err)
	}
	if err := f.removeContainers(t.Context(), "volume="+name); err != nil {
		t.Fatal(err)
	}
	if err := f.Remove(t.Context(), name); err != nil {
		t.Fatal(err)
	}
	if left := append(f.docker.Volumes(), f.m.Files(f.Dir)...); len(left) != 0 {
		t.Errorf("left %q", left)
	}
}

// A removal that was given up on leaves no record, as Docker may finish it with nobody there: what is left of the volume is not ready.
func TestRemoveVolumeGivenUpOn(t *testing.T) {
	t.Parallel()
	f := setup(t)
	if err := f.prepare(lock1); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	f.docker.Removed = cancel
	if err := f.Remove(ctx, f.Volume("o/r", lock1)); err == nil {
		t.Error("no error")
	}
	if left := append(f.docker.Volumes(), f.m.Files(f.Dir)...); len(left) != 0 {
		t.Errorf("left %q", left)
	}
}
