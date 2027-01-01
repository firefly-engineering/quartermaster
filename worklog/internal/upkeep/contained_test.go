package upkeep

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/firefly-engineering/quartermaster/internal/vocab"
	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/container"
	"github.com/firefly-engineering/quartermaster/worklog/internal/container/containertest"
	"github.com/firefly-engineering/quartermaster/worklog/internal/environment"
	"github.com/firefly-engineering/quartermaster/worklog/internal/machine"
	"github.com/firefly-engineering/quartermaster/worklog/internal/machine/machinetest"
)

// docks is the Docker of this machine, "", and of shirka, whose projects o/r and o/s work in the container
// environment "ship".
type docks struct {
	*fixture
	at    map[string]*dock
	locks map[string]string // the flake.lock of each project's trunk, "" for one that does not read
	// removals are the machines on which a removal was started, for the test to run (remove).
	removals []string
}

type dock struct {
	*containertest.Docker
	m    *machinetest.Fake
	dir  string
	gone bool // the machine is not reachable
}

func (d *dock) store(base string) container.Store {
	return container.Store{Machine: d.m, Base: base, Dir: "/work/containers", Locks: d.dir}
}

func (d *dock) Look(ctx context.Context, do func(context.Context, container.Store) error) error {
	if d.gone {
		return machine.ErrNotReachable
	}
	return do(ctx, d.store(""))
}

func (d *dock) Remove(ctx context.Context, name string) error { return d.store("").Remove(ctx, name) }

const (
	base1, base2 = "path:/g#one", "path:/g#two"
	lock1, lock2 = "1111111111", "2222222222"
	keepUnused   = 24 * time.Hour
)

func dockside(t *testing.T) *docks {
	t.Helper()
	f := &docks{fixture: setup(t), at: map[string]*dock{}, locks: map[string]string{repo: lock1, other: lock1}}
	f.checkout(other)
	for _, name := range []string{"", "shirka"} {
		programs := map[string]machinetest.Program{}
		d := &dock{Docker: containertest.New(), m: machinetest.New(programs), dir: t.TempDir()}
		if err := d.On(t.Context(), d.m, programs, "/bin"); err != nil {
			t.Fatal(err)
		}
		f.at[name] = d
	}
	f.k.Config.Environment = nil
	f.k.Config.Projects.Environment = config.EnvironmentNames{"ship"}
	f.base(base1)
	f.k.Config.Prepare.KeepUnused = config.Duration(keepUnused)
	f.k.Containers = func(m string) (Containers, error) { return f.at[m], nil }
	f.k.StartRemoval = func(m, _ string) error { f.removals = append(f.removals, m); return nil }
	f.k.Contained = func(_, name, m string) (environment.Preparer, error) {
		return volumeOf{f, f.at[m].store(f.k.Config.Environment[name].Base)}, nil
	}
	return f
}

// base has the environment ship name base.
func (f *docks) base(base string) {
	f.k.Config.Environment = map[string]config.Environment{"ship": {Kind: config.KindContainer, Base: base}}
}

// away has the projects work on shirka alone.
func (f *docks) away() {
	f.k.Config.Machine = map[string]config.Machine{"shirka": {Rex: "shirka", Capabilities: []string{config.KindContainer}}, "ash": {}}
	f.k.Config.Projects.Repos = map[string]config.Project{}
	for _, r := range []string{repo, other} {
		f.k.Config.Projects.Repos[r] = config.Project{Environment: config.EnvironmentNames{"ship"}, Pool: []string{"shirka"}}
	}
}

type volumeOf struct {
	f *docks
	s container.Store
}

func (v volumeOf) Prepared(ctx context.Context, repo string) (string, bool, error) {
	lock := v.f.locks[repo]
	if lock == "" {
		return "", false, errors.New("no flake.lock at trunk")
	}
	_, ready, err := v.s.Find(ctx, repo, lock)
	return v.s.Volume(repo, lock), ready, err
}

func (volumeOf) PrepareFor(context.Context, string, func(string)) error { return nil }

// make makes the volume of repo on machine m for lock and base, and the base, whose image is base's own, and gives its name.
func (f *docks) make(m, repo, lock, base string) string {
	f.t.Helper()
	d := f.at[m]
	d.Image = "sha256:" + base
	s := d.store(base)
	if err := s.Prepare(f.t.Context(), container.Project{Repo: repo, Lock: lock, Send: func(context.Context) (string, func() error, error) {
		return "/work/trunk", func() error { return nil }, nil
	}}, func(string) {}); err != nil {
		f.t.Fatal(err)
	}
	return s.Volume(repo, lock)
}

func tag(base string) string { return container.Store{Base: base}.Tag() }

// remove runs the removals that were started since the last time, and reports whether anything went.
func (f *docks) remove() (went bool) {
	f.t.Helper()
	for _, m := range f.removals {
		some, err := f.k.Remove(f.t.Context(), m, func(string) {})
		if err != nil {
			f.t.Fatal(err)
		}
		went = went || some
	}
	f.removals = nil
	return went
}

// removes is a tick, which removes nothing itself, then what it started, then the tick that tells of it.
func (f *docks) removes() vocab.Tended {
	f.t.Helper()
	if out := f.tend(nil); len(out.Removed) != 0 {
		f.t.Errorf("the tick itself removed %q", out.Removed)
	}
	f.remove()
	return f.tend(nil)
}

// goes is a tick, which must find want unused and not remove it, then one just before its time, and one at it, which must.
func (f *docks) goes(on string, want ...string) {
	f.t.Helper()
	for _, after := range []time.Duration{0, keepUnused - time.Second} {
		f.now = f.now.Add(after)
		if out := f.tend(nil); len(out.Removed)+len(f.removals) != 0 {
			f.t.Errorf("removed %q, or on %q, before their time", out.Removed, f.removals)
		}
	}
	since := f.now.Add(time.Second - keepUnused).Format("2006-01-02 15:04 UTC")
	f.now = f.now.Add(time.Second)
	for i, name := range want {
		want[i] = "removed " + on + name + ", unused since " + since
	}
	slices.Sort(want)
	if out := f.removes(); !slices.Equal(out.Removed, want) {
		f.t.Errorf("removed %q, want %q", out.Removed, want)
	}
	if out := f.tend(nil); len(out.Removed) != 0 {
		f.t.Errorf("told twice of %q", out.Removed)
	}
}

func (f *docks) has(m string, images, volumes []string) {
	f.t.Helper()
	slices.Sort(images)
	slices.Sort(volumes)
	if got := f.at[m].Images(); !slices.Equal(got, images) {
		f.t.Errorf("images %q, want %q", got, images)
	}
	if got := f.at[m].Volumes(); !slices.Equal(got, volumes) {
		f.t.Errorf("volumes %q, want %q", got, volumes)
	}
	if got := f.at[m].m.Files("/work/containers"); len(got) != len(volumes) {
		f.t.Errorf("records %q, want those of %q", got, volumes)
	}
}

// An old base goes after its time, and so do a volume of the current lock made from it and those of a project that left
// containers. What the worklog did not name stays, as does the current.
func TestPruneContainers(t *testing.T) {
	t.Parallel()
	for _, on := range []string{"", "shirka"} {
		t.Run("on "+on, func(t *testing.T) {
			t.Parallel()
			f := dockside(t)
			label := ""
			if on != "" {
				f.away()
				label = on + ":"
			}
			d := f.at[on]
			old := f.make(on, repo, lock1, base1)
			left := f.make(on, other, lock1, base1)
			f.base(base2)
			current := f.make(on, repo, lock1, base2)
			d.Volume("qm-container-mine")
			d.Volume("web-data")
			d.Tag("sha256:mine", "qm-container-base:mine")
			d.Tag("sha256:mine", "web:latest")
			f.k.Config.Projects.Repos = maps.Clone(f.k.Config.Projects.Repos)
			if f.k.Config.Projects.Repos == nil {
				f.k.Config.Projects.Repos = map[string]config.Project{}
			}
			f.k.Config.Projects.Repos[other] = config.Project{Isolation: []string{config.KindHost}}
			f.goes(label, tag(base1), old, left)
			if got, want := d.Volumes(), []string{current, "qm-container-mine", "web-data"}; !slices.Equal(got, slices.Sorted(slices.Values(want))) {
				t.Errorf("volumes %q, want %q", got, want)
			}
			if got, want := d.Images(), []string{"qm-container-base:mine", tag(base2), "web:latest"}; !slices.Equal(got, slices.Sorted(slices.Values(want))) {
				t.Errorf("images %q, want %q", got, want)
			}
			if got := d.m.Files("/work/containers"); len(got) != 1 {
				t.Errorf("records %q, want the current one's", got)
			}
		})
	}
}

// With no container environment left, everything goes.
func TestPruneContainersLastBase(t *testing.T) {
	t.Parallel()
	f := dockside(t)
	v := f.make("", repo, lock1, base1)
	f.k.Config.Environment, f.k.Config.Projects.Environment = nil, nil
	f.goes("", tag(base1), v)
	f.has("", nil, nil)
}

// What a container uses stays, though its time goes on; so does the current volume of a project that has an open run
// in containers, and the last one made while the current one is not.
func TestPruneContainersKeeps(t *testing.T) {
	t.Parallel()
	f := dockside(t)
	quiet := func(what string) {
		t.Helper()
		for range 2 {
			if out := f.tend(nil); len(out.Removed)+len(f.removals) != 0 {
				t.Errorf("%s: removed %q, or on %q", what, out.Removed, f.removals)
			}
			f.now = f.now.Add(2 * keepUnused)
		}
	}
	first := f.make("", repo, lock1, base1)
	second := f.make("", repo, "3333333333", base1)
	d := f.at[""]
	d.Start("run", "volume="+first, "ancestor=sha256:"+base1)
	f.base(base2)
	f.locks[repo] = lock2
	quiet("a mounted volume, its base, and the last volume while the next is not made")
	f.has("", []string{tag(base1)}, []string{first, second})

	if _, err := d.store("").Machine.Run(t.Context(), machine.Command{Program: "docker", Args: []string{"rm", "--force", "run"}}); err != nil {
		t.Fatal(err)
	}
	if out := f.removes(); len(out.Removed) != 2 {
		t.Errorf("removed %q, want what the container used", out.Removed)
	}
	f.has("", nil, []string{second})
	current := f.make("", repo, lock2, base2)
	f.goes("", second)

	f.k.Config.Projects.Environment, f.open[repo] = nil, true
	quiet("an open run's current volume")
	f.has("", []string{tag(base2)}, []string{current})
	f.open[repo] = false
	f.goes("", current)
}

// A project that names a container beside a vm keeps its current volume, whichever it names first, until its isolation no longer accepts
// a container.
func TestPruneContainersSeveralEnvironments(t *testing.T) {
	t.Parallel()
	for _, names := range []config.EnvironmentNames{{"far", "ship"}, {"ship", "far"}} {
		f := dockside(t)
		f.away()
		f.k.Config.Environment["far"] = config.Environment{Kind: config.KindVM}
		both := config.Project{Environment: names, Pool: []string{"ash", "shirka"}}
		f.k.Config.Projects.Repos[repo] = both
		volume := f.make("shirka", repo, lock1, base1)
		for range 2 {
			if out, err := f.k.Tend(t.Context(), vocab.Tend{}); err != nil || len(out.Removed)+len(f.removals) != 0 {
				t.Errorf("%q: removed %q, or on %q, %v", names, out.Removed, f.removals, err)
			}
			f.now = f.now.Add(2 * keepUnused)
		}
		both.Isolation = []string{config.KindVM}
		f.k.Config.Projects.Repos[repo] = both
		delete(f.k.Config.Environment, "far") // its table is not complete, which a tick warns of
		f.goes("shirka:", volume)
	}
}

// A machine that does not answer is left alone, says nothing, and its times go on; one that no longer declares containers is not asked.
func TestPruneContainersUnreachable(t *testing.T) {
	t.Parallel()
	f := dockside(t)
	f.away()
	f.make("shirka", repo, lock1, base1)
	f.base(base2)
	f.tend(nil)
	f.now = f.now.Add(keepUnused)
	f.at["shirka"].gone = true
	if out := f.tend(nil); len(out.Removed)+len(f.removals) != 0 {
		t.Errorf("removed %q, or on %q", out.Removed, f.removals)
	}
	m := f.k.Config.Machine["shirka"]
	f.at["shirka"].gone = false
	if out := f.removes(); len(out.Removed) != 1 || !strings.Contains(out.Removed[0], "shirka:"+tag(base1)+", unused since 2026-12-31 12:00 UTC") { // the volume is the last one
		t.Errorf("removed %q", out.Removed)
	}

	f.make("shirka", repo, lock1, base1)
	f.tend(nil)
	f.k.Config.Machine["shirka"] = config.Machine{Rex: "shirka"}
	f.now = f.now.Add(keepUnused)
	ran := len(f.at["shirka"].m.Ran())
	if out := f.tend(nil); len(out.Removed)+len(f.removals) != 0 || len(f.at["shirka"].m.Ran()) != ran {
		t.Errorf("removed %q, or asked", out.Removed)
	}
	f.k.Config.Machine["shirka"] = m
	if out := f.tend(nil); len(out.Removed)+len(f.removals) != 0 {
		t.Errorf("removed %q by a time from before it was declared again", out.Removed)
	}
}

// When it cannot be told what is in use, nothing goes on that machine, whatever its time, and why is said.
func TestPruneContainersUnknown(t *testing.T) {
	t.Parallel()
	for want, broken := range map[string]func(*docks){
		"no flake.lock at trunk":   func(f *docks) { f.locks[repo] = "" },
		`environment "bare" lacks`: func(f *docks) { f.k.Config.Environment["bare"] = config.Environment{Kind: config.KindContainer} },
		"Cannot connect":           func(f *docks) { f.at[""].Down = true },
		"a record that does not read": func(f *docks) {
			f.k.Config.Projects.Environment = nil
			f.k.OpenRunIn = func(string, string) (bool, error) { return false, errors.New("a record that does not read") }
		},
		"no such file": func(f *docks) { // the project of a volume may have been there
			if err := os.RemoveAll(f.k.Config.Projects.Root); err != nil {
				f.t.Fatal(err)
			}
		},
	} {
		t.Run(want, func(t *testing.T) {
			t.Parallel()
			f := dockside(t)
			f.make("", repo, lock1, base1)
			f.base(base2)
			f.tend(nil)
			f.now = f.now.Add(2 * keepUnused)
			broken(f)
			out, err := f.k.Tend(t.Context(), vocab.Tend{})
			if err != nil || len(out.Removed)+len(f.removals) != 0 || len(out.Warnings) != 1 || !strings.Contains(out.Warnings[0], want) {
				t.Errorf("%+v, %v", out, err)
			}
			if got := f.at[""].Images(); len(got) != 1 {
				t.Errorf("images %q", got)
			}
		})
	}
}

// The project of a volume is known by its checkout alone, whatever its name; with its owner's directory not there, as a link to a
// disk that is not mounted, its volume may be anyone's.
func TestPruneContainersUnlisted(t *testing.T) {
	t.Parallel()
	f := dockside(t)
	const hidden = "p/.github"
	f.checkout(hidden)
	f.locks[hidden] = lock1
	f.make("", hidden, lock1, base1)
	for range 2 {
		if out := f.tend(nil); len(out.Removed)+len(f.removals) != 0 {
			t.Errorf("removed %q, or on %q", out.Removed, f.removals)
		}
		f.now = f.now.Add(2 * keepUnused)
	}
	owner := filepath.Join(f.k.Config.Projects.Root, "p")
	if err := os.RemoveAll(owner); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(owner+"-unmounted", owner); err != nil {
		t.Fatal(err)
	}
	unread := func(at string) {
		t.Helper()
		if out, err := f.k.Tend(t.Context(), vocab.Tend{}); err != nil || len(out.Removed)+len(f.removals) != 0 || len(out.Warnings) != 1 || !strings.Contains(out.Warnings[0], at+" in projects.root does not read") {
			t.Errorf("%+v, %v", out, err)
		}
	}
	unread(owner)
	if err := errors.Join(os.Remove(owner), os.Mkdir(owner, 0o755), os.Symlink(owner+"-unmounted", filepath.Join(owner, ".github"))); err != nil {
		t.Fatal(err)
	}
	unread(filepath.Join(owner, ".github"))
}

// What is of use again when its turn comes stays: by the trunk, by the configuration as it is then, or as that has the pruning off.
func TestRemoveLooksAgain(t *testing.T) {
	t.Parallel()
	for name, again := range map[string]func(f *docks, old string) Keeper{
		"the lock is back": func(f *docks, _ string) Keeper { f.locks[repo] = lock1; return f.k },
		"the base is back": func(f *docks, _ string) Keeper {
			k := f.k
			k.Config.Environment = map[string]config.Environment{"ship": {Kind: config.KindContainer, Base: base1}}
			k.Contained = func(_, _, m string) (environment.Preparer, error) { return volumeOf{f, f.at[m].store(base1)}, nil }
			return k
		},
		"off": func(f *docks, _ string) Keeper { k := f.k; k.Config.Prepare.Auto = false; return k },
		"in use": func(f *docks, old string) Keeper {
			f.at[""].Start("run", "volume="+old, "ancestor=sha256:"+base1)
			return f.k
		},
		"cannot tell": func(f *docks, _ string) Keeper { f.locks[repo] = ""; return f.k },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := dockside(t)
			old, next := f.make("", repo, lock1, base1), base2
			if name == "the lock is back" {
				f.locks[repo], next = lock2, base1
			}
			f.base(next)
			both := []string{old, f.make("", repo, f.locks[repo], next)}
			slices.Sort(both)
			f.tend(nil)
			f.now = f.now.Add(keepUnused)
			f.tend(nil)
			if len(f.removals) != 1 {
				t.Fatalf("removals on %q", f.removals)
			}
			k := again(f, old)
			f.k.Afresh = func() (Keeper, error) { return k, nil }
			if f.remove() {
				t.Error("something went")
			}
			if got := f.at[""].Volumes(); !slices.Equal(got, both) || !slices.Contains(f.at[""].Images(), tag(base1)) {
				t.Errorf("volumes %q, want %q; images %q", got, both, f.at[""].Images())
			}
		})
	}
}

// One that cannot be removed keeps none of the others from going, and is tried again after a while, as it is told each time.
func TestRemoveFails(t *testing.T) {
	t.Parallel()
	f := dockside(t)
	v := f.make("", repo, lock1, base1)
	f.k.Config.Environment, f.k.Config.Projects.Environment = nil, nil
	f.tend(nil)
	f.now = f.now.Add(keepUnused)
	slow := context.DeadlineExceeded
	f.k.Containers = func(m string) (Containers, error) { return stuck{f.at[m], v, slow}, nil }
	tick := func(removed, warned, removals int) {
		t.Helper()
		out, err := f.k.Tend(t.Context(), vocab.Tend{})
		if err != nil || len(out.Removed) != removed || len(out.Warnings) != warned || len(f.removals) != removals {
			t.Errorf("%+v, %v, %d removals", out, err, len(f.removals))
		}
		f.remove()
	}
	tick(0, 0, 1) // the volume, by name the first, takes all the time
	tick(0, 1, 1) // so the base is next
	tick(1, 0, 0)
	if got := f.at[""].Volumes(); !slices.Equal(got, []string{v}) || len(f.at[""].Images()) != 0 {
		t.Errorf("volumes %q, images %q", got, f.at[""].Images())
	}
	f.now = f.now.Add(2 * vocab.DefaultRetryBase)
	slow = nil
	tick(0, 0, 1)
	tick(1, 0, 0)
	f.has("", nil, nil)
	if failed, err := filepath.Glob(filepath.Join(f.k.Dir, "failed", "*")); err != nil || len(failed) != 0 {
		t.Errorf("failures %q, %v", failed, err)
	}
}

// stuck fails to remove one thing, unless err is nil.
type stuck struct {
	*dock
	name string
	err  error
}

func (s stuck) Remove(ctx context.Context, name string) error {
	if name == s.name && s.err != nil {
		return s.err
	}
	return s.dock.Remove(ctx, name)
}

// What a removal did that no tick told yet is told with what the next did.
func TestRemoveKeepsUntold(t *testing.T) {
	t.Parallel()
	f := dockside(t)
	f.make("", repo, lock1, base1)
	f.base(base2)
	f.tend(nil)
	f.now = f.now.Add(keepUnused)
	f.tend(nil)
	if err := write(filepath.Join(f.k.outcomes(), here+".json"), outcome{Removed: []string{"before"}, Warnings: []string{"careful"}}); err != nil {
		t.Fatal(err)
	}
	f.remove()
	out, err := f.k.Tend(t.Context(), vocab.Tend{})
	if err != nil || len(out.Removed) != 2 || out.Removed[0] != "before" || !slices.Equal(out.Warnings, []string{"careful"}) {
		t.Errorf("%+v, %v", out, err)
	}
}

// A preparation by hand that comes while a tick looks at the Docker waits for nothing, and the tick then starts no removal beside it.
func TestPreparationWhileTickLooks(t *testing.T) {
	t.Parallel()
	f := dockside(t)
	f.make("", repo, lock1, base1)
	f.base(base2)
	f.tend(nil)
	f.now = f.now.Add(keepUnused)
	u := vocab.Unprepared{Environment: "ship", Repo: repo}
	entered, end, done := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	var once sync.Once
	f.k.Containers = func(m string) (Containers, error) {
		return looked{f.at[m], func() {
			once.Do(func() {
				go func() {
					done <- f.k.ByHand(t.Context(), u, func(l string) { t.Errorf("said %q", l) }, func() error { close(entered); <-end; return nil })
				}()
				<-entered
			})
		}}, nil
	}
	f.tend(nil)
	close(end)
	if err := <-done; err != nil || len(f.removals) != 0 {
		t.Errorf("removals on %q, %v", f.removals, err)
	}
}

type looked struct {
	*dock
	looks func()
}

func (l looked) Look(ctx context.Context, do func(context.Context, container.Store) error) error {
	l.looks()
	return l.dock.Look(ctx, do)
}

// A Docker that hangs, on a machine that answers else, is told of, and no other removal waits for it.
func TestPruneContainersHangs(t *testing.T) {
	t.Parallel()
	f := dockside(t)
	f.make("", repo, lock1, base1)
	f.k.Config.Environment, f.k.Config.Projects.Environment = nil, nil
	f.tend(nil)
	f.now = f.now.Add(keepUnused)
	hung := fmt.Errorf("%w: %w", machine.ErrNotReachable, context.DeadlineExceeded)
	tells := func(c Containers, removals int) {
		t.Helper()
		f.k.Containers = func(string) (Containers, error) { return c, nil }
		if out, err := f.k.Tend(t.Context(), vocab.Tend{}); err != nil || len(out.Removed) != 0 || len(out.Warnings) != 1 || len(f.removals) != removals {
			t.Errorf("%+v, %v, %d removals", out, err, len(f.removals))
		}
	}
	tells(hangs{f.at[""], hung, nil}, 0)
	f.k.Containers = func(string) (Containers, error) { return hangs{f.at[""], nil, hung}, nil }
	f.tend(nil)
	if f.remove() {
		t.Error("something went")
	}
	tells(hangs{f.at[""], nil, hung}, 1) // for the base: the volume, which failed, is tried again later
}

type hangs struct {
	*dock
	look, remove error
}

func (h hangs) Look(ctx context.Context, do func(context.Context, container.Store) error) error {
	if h.look != nil {
		return h.look
	}
	return h.dock.Look(ctx, do)
}

func (h hangs) Remove(context.Context, string) error { return h.remove }

// Nothing is removed while a preparation runs on the machine, nor while one that a tick started is still to come.
func TestPruneContainersBesidePreparation(t *testing.T) {
	t.Parallel()
	f := dockside(t)
	f.make("", repo, lock1, base1)
	f.base(base2)
	f.tend(nil)
	f.now = f.now.Add(keepUnused)
	u := vocab.Unprepared{Environment: "ship", Repo: repo}
	err := f.k.ByHand(t.Context(), u, func(string) {}, func() error {
		f.tend(nil)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if f.tend(nil, u); len(f.started) != 1 || len(f.removals) != 0 {
		t.Errorf("started %v, and removals on %q", f.started, f.removals)
	}
	f.finish(u)
	if out := f.removes(); len(out.Removed) != 1 {
		t.Errorf("removed %q", out.Removed)
	}
}

// While a removal goes on, from the tick that starts it, a tick waits for nothing and asks that Docker nothing, and a preparation waits and is told for what.
func TestPreparationBesideRemoval(t *testing.T) {
	t.Parallel()
	f := dockside(t)
	f.make("", repo, lock1, base1)
	f.base(base2)
	f.tend(nil)
	f.now = f.now.Add(keepUnused)
	u := vocab.Unprepared{Environment: "ship", Repo: repo}
	queued := func() {
		t.Helper()
		out := f.tend(nil, u)
		if len(out.Images) != 1 || out.Images[0].State != vocab.ImageQueued || out.Images[0].Behind != "the removal of unused bases and volumes" || len(out.Removed) != 0 {
			t.Errorf("%+v", out)
		}
	}
	f.tend(nil)
	queued()
	said, done := make(chan string, 1), make(chan error, 1)
	f.k.Containers = func(m string) (Containers, error) {
		return watched{f.at[m], func() {
			queued()
			go func() {
				done <- f.k.ByHand(t.Context(), u, func(l string) { said <- l }, func() error { return nil })
			}()
			if l := <-said; l != "waiting for the removal of unused bases and volumes to end" {
				t.Errorf("said %q", l)
			}
		}}, nil
	}
	if len(f.removals) != 1 || !f.remove() {
		t.Errorf("removals on %q", f.removals)
	}
	if err := <-done; err != nil || len(f.started) != 0 {
		t.Errorf("started %v, %v", f.started, err)
	}
}

// A removal starts on nothing more once it had its time, and one that was killed told what it did: the next goes on from there.
func TestRemoveGoesOn(t *testing.T) {
	t.Parallel()
	f := dockside(t)
	f.make("", repo, lock1, base1)
	f.make("", other, lock1, base1)
	f.k.Config.Environment, f.k.Config.Projects.Environment = nil, nil
	f.tend(nil)
	f.now = f.now.Add(keepUnused)
	f.k.Containers = func(m string) (Containers, error) {
		return watched{f.at[m], func() { f.now = f.now.Add(removing) }}, nil
	}
	f.tend(nil)
	f.remove()
	at := f.k.place("")
	if err := at.set(running{Since: f.now, Auto: true, Removes: map[string]time.Time{"killed": f.now}}); err != nil {
		t.Fatal(err)
	}
	for i := range 3 {
		if out := f.tend(nil); len(out.Removed) != 1 {
			t.Errorf("removal %d: removed %q, want one", i, out.Removed)
		}
		f.remove()
	}
	f.has("", nil, nil)
	if failed, err := filepath.Glob(filepath.Join(f.k.Dir, "failed", "*")); err != nil || len(failed) != 0 {
		t.Errorf("failures %q, %v", failed, err)
	}
}

// A removal that cannot start is told of and gives up the place; one that finds a preparation came before it does nothing.
func TestRemoveNotStarted(t *testing.T) {
	t.Parallel()
	f := dockside(t)
	f.make("", repo, lock1, base1)
	f.base(base2)
	f.tend(nil)
	f.now = f.now.Add(keepUnused)
	start := f.k.StartRemoval
	f.k.StartRemoval = func(string, string) error { return errors.New("no executable") }
	if out, err := f.k.Tend(t.Context(), vocab.Tend{}); err != nil || len(out.Warnings) != 1 || !strings.Contains(out.Warnings[0], "no executable") {
		t.Errorf("%+v, %v", out, err)
	}
	f.k.StartRemoval = start
	f.tend(nil)
	if len(f.removals) != 1 {
		t.Fatalf("removals on %q", f.removals)
	}
	if err := f.k.ByHand(t.Context(), vocab.Unprepared{Environment: "ship", Repo: repo}, func(string) {}, func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	if f.remove() || len(f.at[""].Images()) != 1 {
		t.Error("removed after a preparation took the place")
	}
}

type watched struct {
	*dock
	removes func()
}

func (w watched) Remove(ctx context.Context, name string) error {
	w.removes()
	return w.dock.Remove(ctx, name)
}

// Off, no Docker is asked.
func TestPruneContainersOff(t *testing.T) {
	t.Parallel()
	f := dockside(t)
	f.away()
	f.k.Config.Prepare.Auto = false
	f.tend(nil)
	for name, d := range f.at {
		if ran := d.m.Ran(); len(ran) != 0 {
			t.Errorf("machine %q ran %+v", name, ran)
		}
	}
}
