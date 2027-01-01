package upkeep

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/firefly-engineering/quartermaster/internal/vocab"
	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/environment"
	"github.com/firefly-engineering/quartermaster/worklog/internal/filelock"
	"github.com/firefly-engineering/quartermaster/worklog/internal/machine"
	"github.com/firefly-engineering/quartermaster/worklog/internal/vm"
	"github.com/firefly-engineering/quartermaster/worklog/internal/vm/vmtest"
)

// fixture is a Keeper of the vm environment "far", which every project works in, over a fake Tart, and of the
// machine "shirka". What Tend starts is kept, for the test to run (finish).
type fixture struct {
	*vmtest.Fake
	t       *testing.T
	k       Keeper
	now     time.Time
	free    uint64
	started []vocab.Unprepared
	said    []string
	open    map[string]bool // projects with an open run claimed in far
	made    time.Duration   // what the last template was made after the first
	shirka  *shirka
}

// shirka is a machine that has a devshell for each project prepared.
type shirka struct {
	lock     string
	prepared map[string]bool
	err      error
}

func (s *shirka) Prepared(_ context.Context, repo string) (string, bool, error) {
	if s.err != nil {
		return "", false, s.err
	}
	name := repo + "@" + s.lock
	return name, s.prepared[name], nil
}

func (s *shirka) PrepareFor(_ context.Context, repo string, _ func(string)) error {
	s.prepared[repo+"@"+s.lock] = true
	return nil
}

const repo, other = "o/r", "o/s"

var (
	template = vocab.Unprepared{Environment: "far", Repo: repo}
	base     = vocab.Unprepared{Environment: "far"}
)

func setup(t *testing.T) *fixture {
	t.Helper()
	dir := t.TempDir()
	key := filepath.Join(dir, "key")
	if err := os.WriteFile(key+".pub", []byte("ssh-ed25519 AAAA\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	f := &fixture{Fake: vmtest.New(t, "ash-devbox", "qm-vm-", "qm-vm-base-mine", "qm-vm-template-a-b-c-d"), t: t,
		now: time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC), free: 200 * gb, open: map[string]bool{},
		shirka: &shirka{lock: "1", prepared: map[string]bool{}}}
	none := ""
	cfg := config.Defaults()
	cfg.Environment = map[string]config.Environment{"far": {Kind: config.KindVM, Base: "path:/guests#agent", SSHKey: key, SSHUser: "devbox", MemoryGB: 8, Builders: &none}}
	cfg.Projects = config.Projects{Root: filepath.Join(dir, "src"), Environment: config.EnvironmentNames{"far"}}
	f.k = Keeper{Config: cfg, Dir: filepath.Join(dir, "upkeep"),
		VM: vm.Paths{Tart: vmtest.Tart, SSH: vmtest.SSH, Nix: vmtest.Nix, Git: vmtest.Git, Host: f.Host(), Dir: filepath.Join(dir, "state"), Run: f.Run, Start: f.Start,
			Bounds: vm.Bounds{Builder: 100 * time.Millisecond, Install: 100 * time.Millisecond, Boot: 100 * time.Millisecond, Poll: time.Millisecond}},
		Elsewhere:  func(string, string) (environment.Preparer, error) { return f.shirka, nil },
		Containers: func(string) (Containers, error) { return nil, nil },
		OpenRunIn:  func(repo, _ string) (bool, error) { return f.open[repo], nil },
		Free:       func() (uint64, error) { return f.free, nil },
		Start:      func(u vocab.Unprepared, _ string) error { f.started = append(f.started, u); return nil },
		Now:        func() time.Time { return f.now },
	}
	f.checkout(repo)
	return f
}

func (f *fixture) checkout(repo string) {
	f.t.Helper()
	if err := os.MkdirAll(filepath.Join(f.k.Config.Projects.Root, repo), 0o755); err != nil {
		f.t.Fatal(err)
	}
}

// tend is a tick that bosun makes for projects, with work that waits for demand.
func (f *fixture) tend(projects []string, demand ...vocab.Unprepared) vocab.Tended {
	f.t.Helper()
	out, err := f.k.Tend(f.t.Context(), vocab.Tend{Projects: projects, Demand: demand})
	if err != nil {
		f.t.Fatal(err)
	}
	if len(out.Warnings) != 0 {
		f.t.Errorf("warnings %q", out.Warnings)
	}
	return out
}

// finish runs what was started since the last finish, which must be want.
func (f *fixture) finish(want ...vocab.Unprepared) {
	f.t.Helper()
	if !slices.Equal(f.started, want) {
		f.t.Fatalf("started %v, want %v", f.started, want)
	}
	for _, u := range f.started {
		if err := f.k.Make(f.t.Context(), u, func(l string) { f.said = append(f.said, l) }); err != nil {
			f.t.Fatal(err)
		}
		f.date()
	}
	f.started = nil
}

// date gives a template that was just made a time of its own, after the others: made at once, they could share one.
func (f *fixture) date() {
	files, err := filepath.Glob(filepath.Join(f.k.VM.Dir, "programs", "*"))
	if err != nil {
		f.t.Fatal(err)
	}
	for _, file := range files {
		if fi, err := os.Stat(file); err == nil && fi.ModTime().Before(time.Now().Add(-time.Hour)) {
			continue // dated
		}
		f.made += time.Second
		when := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC).Add(f.made)
		if err := os.Chtimes(file, when, when); err != nil {
			f.t.Fatal(err)
		}
	}
}

// ready has everything prepared that work in projects needs.
func (f *fixture) ready(projects ...string) {
	f.t.Helper()
	var demand []vocab.Unprepared
	for _, p := range projects {
		demand = append(demand, vocab.Unprepared{Environment: "far", Repo: p})
	}
	for range 10 {
		f.tend(projects, demand...)
		if len(f.started) == 0 {
			return
		}
		f.finish(f.started...)
	}
	f.t.Fatal("never ready")
}

func (f *fixture) images(kind string) []string {
	var out []string
	for _, m := range f.Machines() {
		if strings.HasPrefix(m, "qm-vm-"+kind+"-") && m != "qm-vm-base-mine" && m != "qm-vm-template-a-b-c-d" {
			out = append(out, m)
		}
	}
	return out
}

// states is each image of out as "<What>: <state>".
func states(out vocab.Tended) []string {
	var all []string
	for _, i := range out.Images {
		all = append(all, i.What()+": "+string(i.State))
	}
	return all
}

func (f *fixture) want(out vocab.Tended, want ...string) {
	f.t.Helper()
	if got := states(out); !slices.Equal(got, want) {
		f.t.Errorf("images %q, want %q", got, want)
	}
}

func (f *fixture) run(repo string) (vm.VM, error) {
	v, err := vm.New(f.k.Config, "far", f.k.VM)
	if err != nil {
		f.t.Fatal(err)
	}
	_, err = v.StartGuest(f.t.Context(), repo, "issue-1")
	return v, err
}

// Work that waits has its base, then its template, prepared one after the other, each once; the ticks meanwhile
// say so and start nothing, and the work then starts.
func TestTendOnDemand(t *testing.T) {
	t.Parallel()
	f := setup(t)
	if _, err := f.run(repo); err == nil {
		t.Fatal("a run started from nothing")
	}
	const theBase, theTemplate = "the base of environment far", "environment far for o/r"
	f.want(f.tend(nil, template), theBase+": started", theTemplate+": queued")
	f.now = f.now.Add(time.Second)
	f.want(f.tend(nil, template), theBase+": running", theTemplate+": queued")
	f.finish(base)
	f.want(f.tend(nil, template), theTemplate+": started")
	// The process has its machine's place while it runs, however long that takes.
	release, err := f.k.place("").try()
	if err != nil {
		t.Fatal(err)
	}
	f.now = f.now.Add(time.Hour)
	f.want(f.tend(nil, template), theTemplate+": running")
	release()
	f.now = f.now.Add(-time.Hour)
	f.finish(template)
	out := f.tend(nil, template)
	f.want(out)
	if !slices.Contains(out.Ready, template) || len(f.started) != 0 {
		t.Errorf("ready %v, started %v", out.Ready, f.started)
	}
	if _, err := f.run(repo); err != nil {
		t.Error(err)
	}
}

// Nothing is prepared for a project that no work waits in, whether its template is missing or outdated. The outdated one
// starts no run, so that the work that comes has the new one made, and stays until that is there, however long that takes. So
// does the base that the environment's new one is made from.
func TestTendOnlyOnDemand(t *testing.T) {
	t.Parallel()
	f := setup(t)
	f.k.Config.Machine = map[string]config.Machine{"shirka": {Rex: "shirka"}, "ash": {}}
	f.k.Config.Projects.Repos = map[string]config.Project{repo: {Pool: []string{"ash", "shirka"}, Isolation: []string{config.KindVM, config.KindPlaypen}}}
	idle := func(when string) {
		t.Helper()
		out := f.tend([]string{repo})
		if f.want(out); len(f.started) != 0 || len(out.Removed) != 0 {
			t.Errorf("%s: started %v, removed %q", when, f.started, out.Removed)
		}
	}
	idle("no template")
	f.ready(repo)
	for name, change := range map[string]func(){
		"lock": func() { f.Edit(func(s *vmtest.State) { s.Lock = "lock 2" }) },
		"base": func() {
			env := f.k.Config.Environment["far"]
			env.Base = "path:/guests#other"
			f.k.Config.Environment["far"] = env
		},
	} {
		old := f.images("template")[0]
		bases := f.images("base")
		change()
		for range 3 {
			f.tend([]string{repo})
			f.now = f.now.Add(48 * time.Hour)
		}
		idle(name)
		if got := f.images("template"); !slices.Equal(got, []string{old}) {
			t.Errorf("%s: templates %q, want the outdated %q alone", name, got, old)
		}
		if got := f.images("base"); !slices.Equal(got, bases) {
			t.Errorf("%s: bases %q, want %q", name, got, bases)
		}
		if _, err := f.run(repo); err == nil {
			t.Fatalf("%s: a run started from the outdated template", name)
		}
		f.said = nil
		f.ready(repo)
		unused := []string{old}
		if name == "base" {
			unused = append(bases, old)
		}
		for _, from := range unused {
			if !strings.Contains(strings.Join(f.said, "\n"), " made from "+from+" ") {
				t.Errorf("%s: said %q, want one made from %s", name, f.said, from)
			}
		}
		v, err := f.run(repo)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if _, err := v.StopGuest(t.Context(), repo, "issue-1"); err != nil {
			t.Fatal(err)
		}
		f.tend([]string{repo})
		f.now = f.now.Add(25 * time.Hour)
		out := f.tend([]string{repo})
		if len(out.Removed) != len(unused) {
			t.Fatalf("%s: removed %q, want %s", name, out.Removed, unused)
		}
		for i, gone := range unused {
			if !strings.Contains(out.Removed[i], gone) {
				t.Errorf("%s: removed %q, want %s", name, out.Removed, unused)
			}
		}
	}
}

// Each machine prepares one thing at a time, a base before any template.
func TestTendOrder(t *testing.T) {
	t.Parallel()
	f := setup(t)
	f.checkout(other)
	f.k.Config.Machine = map[string]config.Machine{"shirka": {Rex: "shirka"}, "ash": {}}
	last := vocab.Unprepared{Environment: "far", Repo: other}
	there, alsoThere := vocab.Unprepared{Machine: "shirka", Repo: repo}, vocab.Unprepared{Machine: "shirka", Repo: other}
	all := []vocab.Unprepared{last, alsoThere, there, template}
	f.want(f.tend(nil, all...), "the base of environment far: started", "environment far for o/r: queued", "environment far for o/s: queued",
		"machine shirka for o/r: started", "machine shirka for o/s: queued")
	f.finish(base, there)
	f.want(f.tend(nil, all...), "environment far for o/r: started", "environment far for o/s: queued", "machine shirka for o/s: started")
	f.finish(template, alsoThere)
	f.want(f.tend(nil, all...), "environment far for o/s: started")
	f.finish(last)
	// A machine that does not answer is asked for nothing, and what Tart does not tell is unknown.
	f.shirka.err = machine.ErrNotReachable
	out := f.tend(nil, there)
	if f.want(out); !slices.Equal(out.Unknown, []vocab.Unprepared{{Machine: "shirka"}}) {
		t.Errorf("unknown %v", out.Unknown)
	}
	f.Edit(func(s *vmtest.State) { s.Fail = map[string]string{"tart list": "boom"} })
	out, err := f.k.Tend(t.Context(), vocab.Tend{Demand: []vocab.Unprepared{template}})
	if err != nil || !slices.Equal(out.Unknown, []vocab.Unprepared{base}) || len(out.Warnings) != 1 {
		t.Errorf("%+v, %v", out, err)
	}
}

// A container of this machine is prepared as another machine's are, its base with its volume, and Tart is asked nothing.
func TestTendContainer(t *testing.T) {
	t.Parallel()
	f := setup(t)
	f.k.Config.Environment["ship"] = config.Environment{Kind: config.KindContainer, Base: "path:/g#agent"}
	ship := &shirka{lock: "1", prepared: map[string]bool{}}
	f.k.Contained = func(_, name, machine string) (environment.Preparer, error) {
		if name != "ship" || machine != "" {
			t.Errorf("asked for environment %q on machine %q", name, machine)
		}
		return ship, nil
	}
	u := vocab.Unprepared{Environment: "ship", Repo: repo}
	f.want(f.tend(nil, u), "environment ship for o/r: started")
	f.finish(u)
	if out := f.tend(nil, u); len(out.Images) != 0 || !slices.Equal(out.Ready, []vocab.Unprepared{u}) {
		t.Errorf("%+v", out)
	}
	ship.lock, ship.err = "2", errors.New("boom")
	out, err := f.k.Tend(t.Context(), vocab.Tend{Demand: []vocab.Unprepared{u}})
	if err != nil || !slices.Equal(out.Unknown, []vocab.Unprepared{u}) {
		t.Errorf("%+v, %v", out, err)
	}
}

// A failure is not tried again before its time, which grows, and is told of until a success; another flake.lock
// is tried at once.
func TestTendFailure(t *testing.T) {
	t.Parallel()
	f := setup(t)
	f.ready(repo)
	f.Edit(func(s *vmtest.State) {
		s.Lock = "lock 2"
		s.Fail = map[string]string{"nix develop": "no such\npackage"}
	})
	fails := func() {
		t.Helper()
		if len(f.started) != 1 {
			t.Fatalf("started %v", f.started)
		}
		f.started = nil
		if err := f.k.Make(t.Context(), template, func(string) {}); err == nil {
			t.Fatal("it did not fail")
		}
	}
	f.tend([]string{repo}, template)
	fails()
	for _, wait := range []time.Duration{10 * time.Minute, 20 * time.Minute} {
		f.now = f.now.Add(wait - time.Second)
		out := f.tend([]string{repo}, template)
		f.want(out, "environment far for o/r: failed")
		if i := out.Images[0]; !strings.Contains(i.Failed, "no such") || !i.Retry.Equal(f.now.Add(time.Second)) {
			t.Errorf("image %+v", i)
		}
		f.now = f.now.Add(time.Second)
		if out = f.tend([]string{repo}, template); out.Images[0].State != vocab.ImageStarted || out.Images[0].Failed == "" {
			t.Errorf("image %+v", out.Images[0])
		}
		fails()
	}
	f.Edit(func(s *vmtest.State) { s.Lock = "lock 3"; s.Fail = nil })
	if out := f.tend([]string{repo}, template); out.Images[0].State != vocab.ImageStarted || out.Images[0].Failed != "" {
		t.Errorf("image %+v", out.Images[0])
	}
	f.finish(template)

	// One that was killed, or never began, failed; one that cannot be started did too.
	f.Edit(func(s *vmtest.State) { s.Lock = "lock 4" })
	f.tend([]string{repo}, template)
	f.now = f.now.Add(handover)
	out := f.tend([]string{repo}, template)
	if f.want(out, "environment far for o/r: failed"); !strings.Contains(out.Images[0].Failed, "ended with no word") {
		t.Errorf("image %+v", out.Images[0])
	}
	f.Edit(func(s *vmtest.State) { s.Lock = "lock 5" })
	f.k.Start = func(vocab.Unprepared, string) error { return errors.New("no executable") }
	out = f.tend([]string{repo}, template)
	if f.want(out, "environment far for o/r: failed"); out.Images[0].Failed != "no executable" {
		t.Errorf("image %+v", out.Images[0])
	}
}

// A preparation whose look at what to make fails is a failure of the image that Tend started it for.
func TestMakeLookFails(t *testing.T) {
	t.Parallel()
	f := setup(t)
	f.k.Config.Machine = map[string]config.Machine{"shirka": {Rex: "shirka"}}
	there := vocab.Unprepared{Machine: "shirka", Repo: repo}
	f.want(f.tend(nil, there), "machine shirka for o/r: started")
	f.shirka.err = errors.New("boom")
	if err := f.k.Make(t.Context(), there, func(string) {}); err == nil {
		t.Fatal("it did not fail")
	}
	f.shirka.err = nil
	out := f.tend(nil, there)
	if f.want(out, "machine shirka for o/r: failed"); out.Images[0].Failed != "boom" {
		t.Errorf("image %+v", out.Images[0])
	}
}

// An image that nothing current names goes after a time, unless a guest is its clone or it is not ours.
func TestTendPrune(t *testing.T) {
	t.Parallel()
	f := setup(t)
	f.ready(repo)
	v, err := f.run(repo)
	if err != nil {
		t.Fatal(err)
	}
	old := append(f.images("base"), f.images("template")...)
	env := f.k.Config.Environment["far"]
	env.Base = "path:/guests#other"
	f.k.Config.Environment["far"] = env
	f.ready(repo)
	tend := func(after time.Duration, removed int) vocab.Tended {
		t.Helper()
		f.now = f.now.Add(after)
		out := f.tend([]string{repo}, template)
		if len(out.Removed) != removed {
			t.Errorf("removed %q, want %d", out.Removed, removed)
		}
		return out
	}
	tend(48*time.Hour, 0) // the guest's
	if _, err := v.StopGuest(t.Context(), repo, "issue-1"); err != nil {
		t.Fatal(err)
	}
	tend(0, 0)
	tend(23*time.Hour, 0)
	f.k.Free = func() (uint64, error) { return uint64(100-20*len(f.images("template"))) * gb, nil }
	out := tend(time.Hour, 2)
	if text := strings.Join(out.Removed, "\n"); !strings.Contains(text, old[0]) || !strings.Contains(text, old[1]+", unused since 2027-01-02 12:00 UTC: 20.0 GB freed, 80.0 GB free") {
		t.Errorf("removed %s, want %q", text, old)
	}
	// A project that moved to no vm keeps its template while it has an open run there.
	f.k.Config.Projects.Environment, f.open[repo] = nil, true
	tend(0, 0)
	tend(25*time.Hour, 0)
	f.open[repo] = false
	tend(0, 0)
	tend(25*time.Hour, 1)
	// The environment goes, and its base with it.
	f.k.Config.Environment = nil
	tend(0, 0)
	tend(25*time.Hour, 1)
	if got := f.Machines(); !slices.Equal(got, []string{"ash-devbox", "qm-vm-", "qm-vm-base-mine", "qm-vm-template-a-b-c-d"}) {
		t.Errorf("machines %q, want the developer's alone", got)
	}
}

// The template of a project that names a vm beside environments of other kinds is made, and kept while it does.
func TestTendSeveralEnvironments(t *testing.T) {
	t.Parallel()
	f := setup(t)
	f.k.Config.Environment["ship"] = config.Environment{Kind: config.KindContainer, Base: "path:/g#agent"}
	f.k.Config.Projects.Environment = config.EnvironmentNames{"ship", "far"}
	f.ready(repo)
	made := f.images("template")
	for range 2 {
		if out := f.tend([]string{repo}); len(out.Removed) != 0 {
			t.Errorf("removed %q", out.Removed)
		}
		f.now = f.now.Add(48 * time.Hour)
	}
	if got := f.images("template"); len(made) != 1 || !slices.Equal(got, made) {
		t.Errorf("templates %q, want %q", got, made)
	}
}

// A flake.lock that changes more often than keep_unused starts no template's time anew: only the last one is kept
// while the next is made.
func TestTendPruneBusyLock(t *testing.T) {
	t.Parallel()
	f := setup(t)
	f.ready(repo)
	first := f.images("template")[0]
	var removed []string
	for i := range 5 {
		removed = append(removed, f.tend([]string{repo}, template).Removed...)
		f.Edit(func(s *vmtest.State) { s.Lock = fmt.Sprintf("lock %d", i+2) })
		f.now = f.now.Add(10 * time.Hour)
		removed = append(removed, f.tend([]string{repo}, template).Removed...) // the new one is not there yet
		f.finish(template)
	}
	if len(removed) != 2 || !strings.Contains(removed[0], first) {
		t.Errorf("removed %q, want two, the first of them %s", removed, first)
	}
	if got := f.images("template"); len(got) != 4 {
		t.Errorf("templates %q, want 4", got)
	}
}

// With the projects' root gone, as a disk not mounted, no image is taken for one of no project.
func TestTendPruneNoRoot(t *testing.T) {
	t.Parallel()
	f := setup(t)
	f.ready(repo)
	if err := os.Rename(f.k.Config.Projects.Root, f.k.Config.Projects.Root+"-gone"); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		out, err := f.k.Tend(t.Context(), vocab.Tend{})
		if err != nil || len(out.Warnings) != 1 || len(out.Removed) != 0 {
			t.Errorf("%+v, %v", out, err)
		}
		f.now = f.now.Add(48 * time.Hour)
	}
}

// Off, nothing is looked at.
func TestTendOff(t *testing.T) {
	t.Parallel()
	f := setup(t)
	f.k.Config.Prepare.Auto = false
	if out := f.tend([]string{repo}, template); !out.Off || len(out.Images) != 0 || len(f.started) != 0 || len(f.Calls()) != 0 {
		t.Errorf("%+v, started %v, calls %q", out, f.started, f.Calls())
	}
}

// A preparation by hand waits for the one that runs, and a tick starts none beside it and tells of it; one that
// was started while another took the place does nothing.
func TestByHand(t *testing.T) {
	t.Parallel()
	f := setup(t)
	f.ready(repo)
	f.Edit(func(s *vmtest.State) { s.Lock = "lock 2" })
	said := make(chan string, 1)
	done := make(chan error, 1)
	ran := false
	err := f.k.ByHand(t.Context(), template, func(l string) { t.Errorf("said %q", l) }, func() error {
		f.want(f.tend([]string{repo}, template), "environment far for o/r: running")
		go func() {
			done <- f.k.ByHand(t.Context(), base, func(l string) { said <- l }, func() error { ran = true; return nil })
		}()
		if l := <-said; l != "waiting for the preparation of environment far for o/r to end" {
			t.Errorf("said %q", l)
		}
		ctx, stop := context.WithCancel(t.Context())
		stop()
		if err := f.k.Make(ctx, template, func(string) {}); !errors.Is(err, context.Canceled) {
			t.Errorf("a second preparation: %v", err)
		}
		return nil
	})
	if err = errors.Join(err, <-done); err != nil || !ran {
		t.Errorf("ran %v, err %v", ran, err)
	}
	if len(f.started) != 0 {
		t.Errorf("started %v", f.started)
	}
}

// A tick has the place until it said what it starts, so that no preparation by hand has its own record overwritten.
func TestTendHoldsThePlace(t *testing.T) {
	t.Parallel()
	f := setup(t)
	start, held := f.k.Start, false
	f.k.Start = func(u vocab.Unprepared, log string) error {
		release, err := f.k.place("").try()
		if err == nil {
			release()
		}
		held = errors.Is(err, filelock.ErrHeld)
		return start(u, log)
	}
	f.want(f.tend(nil, template), "the base of environment far: started", "environment far for o/r: queued")
	if !held {
		t.Error("the place was free while the preparation was started")
	}
	f.finish(base) // which finds the place given up
}

// One by hand that takes the place before the process a tick started does not count that one as failed, unless it had
// its time.
func TestByHandBeforeStarted(t *testing.T) {
	t.Parallel()
	for wait, state := range map[time.Duration]vocab.ImageState{0: vocab.ImageStarted, handover: vocab.ImageFailed} {
		f := setup(t)
		f.ready(repo)
		f.Edit(func(s *vmtest.State) { s.Lock = "lock 2" })
		f.want(f.tend([]string{repo}, template), "environment far for o/r: started")
		f.now = f.now.Add(wait)
		if err := f.k.ByHand(t.Context(), base, func(string) {}, func() error { return nil }); err != nil {
			t.Fatal(err)
		}
		if out := f.tend([]string{repo}, template); len(out.Images) != 1 || out.Images[0].State != state || (out.Images[0].Failed == "") != (wait == 0) {
			t.Errorf("after %s: images %+v, want %s", wait, out.Images, state)
		}
	}
}
