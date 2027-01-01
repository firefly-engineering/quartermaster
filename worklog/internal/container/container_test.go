package container

import (
	"context"
	"os/exec"
	"slices"
	"strings"
	"testing"

	"github.com/firefly-engineering/quartermaster/worklog/internal/container/containertest"
	"github.com/firefly-engineering/quartermaster/worklog/internal/machine/machinetest"
)

type fixture struct {
	Store
	t      *testing.T
	docker *containertest.Docker
	m      *machinetest.Fake
	said   []string
	sent   int // archives on the machine
	sends  int
}

func setup(t *testing.T) *fixture {
	t.Helper()
	programs := map[string]machinetest.Program{}
	f := &fixture{t: t, docker: containertest.New(), m: machinetest.New(programs)}
	if err := f.docker.On(t.Context(), f.m, programs, "/bin"); err != nil {
		t.Fatal(err)
	}
	f.Store = Store{Machine: f.m, Base: "path:/g#agent", Dir: "/work/containers", Locks: t.TempDir()}
	return f
}

func (f *fixture) project(lock string) Project {
	return Project{Repo: "o/r", Lock: lock, Send: func(context.Context) (string, func() error, error) {
		f.sent++
		f.sends++
		return "/work/trunk.tar.gz", func() error { f.sent--; return nil }, nil
	}}
}

func (f *fixture) prepare(lock string) error {
	f.t.Helper()
	return f.Prepare(f.t.Context(), f.project(lock), func(l string) { f.said = append(f.said, l) })
}

func (f *fixture) ready(lock string) bool {
	f.t.Helper()
	_, ok, err := f.Find(f.t.Context(), "o/r", lock)
	if err != nil {
		f.t.Fatal(err)
	}
	return ok
}

const (
	lock1 = "1111111111aaaa"
	lock2 = "2222222222bbbb"
)

// The base is built once, and a volume once for each lock; the next one takes what it can from the last.
func TestPrepareOncePerLock(t *testing.T) {
	t.Parallel()
	f := setup(t)
	if f.ready(lock1) {
		t.Error("ready with nothing made")
	}
	for range 2 {
		if err := f.prepare(lock1); err != nil {
			t.Fatal(err)
		}
	}
	first := f.Volume("o/r", lock1)
	if err := f.prepare(lock2); err != nil {
		t.Fatal(err)
	}
	if !f.ready(lock1) || !f.ready(lock2) {
		t.Error("a volume that was prepared is not ready")
	}
	if n := len(f.docker.Ran("nix ", "load ")); n != 2 {
		t.Errorf("the base took %d commands, want one build and one load: %q", n, f.docker.Ran("nix ", "load "))
	}
	runs := f.docker.Ran("run ")
	if len(runs) != 2 || f.sends != 2 || f.sent != 0 {
		t.Fatalf("%d preparations, %d archives sent, %d left: %q", len(runs), f.sends, f.sent, runs)
	}
	last := `"source=` + first + `","target=/last/nix"`
	if strings.Contains(runs[0], "/last/nix\"") || !strings.Contains(runs[1], last) {
		t.Errorf("the second is not made from the first:\n%s", runs[1])
	}
	if r, _, _ := f.Find(t.Context(), "o/r", lock1); r.Volume != first || !slices.Equal(r.Programs, []string{"claude", "git", "jj"}) {
		t.Errorf("found %+v", r)
	}

	// Another base is another image and another volume.
	other := f.Store
	other.Base = "path:/g#other"
	if _, ok, err := other.Find(t.Context(), "o/r", lock1); ok || err != nil || other.Tag() == f.Tag() || other.Volume("o/r", lock1) == first {
		t.Errorf("another base shares the volume: %v, %v", ok, err)
	}
}

// A preparation that fails leaves no volume, and one that is there half made, or that Docker made for a mount, is not
// ready, and is made again.
func TestPrepareWhole(t *testing.T) {
	t.Parallel()
	f := setup(t)
	f.docker.Fails = "error: attribute 'devShells' missing"
	if err := f.prepare(lock1); err == nil || !strings.Contains(err.Error(), "devShells") {
		t.Errorf("err %v", err)
	}
	if v := f.docker.Volumes(); len(v) != 0 || f.sent != 0 || f.ready(lock1) {
		t.Errorf("left %q, %d archives", v, f.sent)
	}
	f.docker.Fails = ""
	name := f.Volume("o/r", lock1)
	f.docker.Volume(name)
	f.docker.Start("killed", "label="+prepareLabel+"="+name, "volume="+name)
	if f.ready(lock1) {
		t.Error("a volume with no record is ready")
	}
	if err := f.prepare(lock1); err != nil || !f.ready(lock1) {
		t.Errorf("not made again: %v", err)
	}
	// One of the same name that is not the one recorded.
	if _, err := f.Store.docker(t.Context(), "volume", "rm", name); err != nil {
		t.Fatal(err)
	}
	f.docker.Volume(name)
	if f.ready(lock1) {
		t.Error("an empty volume of its name is ready")
	}
}

// Volumes of older locks go, but one that a run has mounted, and one of this lock and another base.
func TestPrune(t *testing.T) {
	t.Parallel()
	f := setup(t)
	other := *f
	other.Base = "path:/g#other"
	for _, prepare := range []func() error{func() error { return f.prepare(lock1) }, func() error { return f.prepare("3333333333") }, func() error { return other.prepare(lock2) }, func() error { return f.prepare(lock2) }} {
		if err := prepare(); err != nil {
			t.Fatal(err)
		}
	}
	busy := f.Volume("o/r", lock1)
	f.docker.Start("run", "volume="+busy)
	var said []string
	if err := f.Prune(t.Context(), f.project(lock2), func(l string) { said = append(said, l) }); err != nil {
		t.Fatal(err)
	}
	want := []string{busy, f.Volume("o/r", lock2), other.Volume("o/r", lock2)}
	slices.Sort(want)
	if got := f.docker.Volumes(); !slices.Equal(got, want) {
		t.Errorf("left %q, want %q; said %q", got, want, said)
	}
}

// A run's container goes with its checkout, and no other's, and its volume stays.
func TestRemoveRun(t *testing.T) {
	t.Parallel()
	f := setup(t)
	if err := f.prepare(lock1); err != nil {
		t.Fatal(err)
	}
	f.docker.Start("mine", "label="+runLabel+"=1", "volume=/work/o/r/issue-1")
	f.docker.Start("next", "label="+runLabel+"=2", "volume=/work/o/r/issue-2")
	f.docker.Start("theirs", "volume=/work/o/r/issue-1")
	for range 2 {
		if err := f.RemoveRun(t.Context(), "/work/o/r/issue-1"); err != nil {
			t.Fatal(err)
		}
	}
	if got := f.docker.Containers(); !slices.Equal(got, []string{"next", "theirs"}) || !f.ready(lock1) {
		t.Errorf("containers %q, volume ready %v", got, f.ready(lock1))
	}
}

func TestLacks(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		set  func(*containertest.Docker)
		want string
	}{
		"rootful":    {func(*containertest.Docker) {}, ""},
		"no options": {func(d *containertest.Docker) { d.Options = "null" }, ""},
		"rootless":   {func(d *containertest.Docker) { d.Options = `["name=seccomp,profile=builtin","name=rootless"]` }, "rootless"},
		"down":       {func(d *containertest.Docker) { d.Down = true }, "does not answer"},
	} {
		f := setup(t)
		c.set(f.docker)
		if why, err := f.Lacks(t.Context()); err != nil || (why == "") != (c.want == "") || !strings.Contains(why, c.want) {
			t.Errorf("%s: %q, %v; want %q", name, why, err, c.want)
		}
	}
}

// The scripts parse, and a quote in what they are given ends no string of theirs.
func TestScripts(t *testing.T) {
	t.Parallel()
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("no sh")
	}
	for name, script := range map[string]string{
		"prepare":       prepareScript,
		"version":       versionScript,
		"volumeVersion": volumeVersionScript,
		"launch":        string(Launch("claude", "/work/it's/issue-1", false)),
		"impure":        string(Launch("cl'aude", "/work/o/r/issue-1", true)),
	} {
		if out, err := exec.CommandContext(t.Context(), sh, "-n", "-c", script).CombinedOutput(); err != nil {
			t.Errorf("%s: %v: %s\n%s", name, err, out, script)
		}
	}
	if !strings.Contains(volumeVersionScript, "bash -c ") {
		t.Errorf("volumeVersionScript does not source devshell in bash: %s", volumeVersionScript)
	}
}

// Every launch evaluates the checkout's own devshell, as the volume is not made again when flake.nix alone changes.
func TestLaunchEvaluatesDevshell(t *testing.T) {
	t.Parallel()
	for impure, want := range map[bool]string{false: " --pure-eval . ", true: " --no-pure-eval . "} {
		if s := string(Launch("claude", "/w", impure)); !strings.Contains(s, "nix print-dev-env --quiet"+want) {
			t.Errorf("impure %v: no%sin\n%s", impure, want, s)
		}
	}
}
