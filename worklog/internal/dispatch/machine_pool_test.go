package dispatch

import (
	"cmp"
	"context"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/firefly-engineering/quartermaster/internal/command"
	"github.com/firefly-engineering/quartermaster/internal/exectest"
	"github.com/firefly-engineering/quartermaster/internal/identity"
	"github.com/firefly-engineering/quartermaster/internal/quota"
	"github.com/firefly-engineering/quartermaster/internal/rex"
	"github.com/firefly-engineering/quartermaster/internal/tracker"
	"github.com/firefly-engineering/quartermaster/internal/tracker/trackertest"
	"github.com/firefly-engineering/quartermaster/internal/vocab"
	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/environment"
	"github.com/firefly-engineering/quartermaster/worklog/internal/machine"
	"github.com/firefly-engineering/quartermaster/worklog/internal/machine/machinetest"
	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
)

// pooled gives o/r a pool of shirka, a Linux machine reached by rex, and ash, this one, a Mac, and
// has it accept only the host; o/r#11 carries labels. The fixture's harness is one that shirka can take,
// but a dispatch there gets no further than chosen: it has no environment (goesThere). asked is each call made on shirka's server.
func (f *fixture) pooled(t *testing.T, labels ...string) (asked func() int) {
	t.Helper()
	f.d.Config.Machine = map[string]config.Machine{
		"shirka": {Rex: "shirka", WorkspaceRoot: "/work", Capabilities: []string{"linux", "nix", "host"}},
		"ash":    {Capabilities: []string{"macos", "nix", "host", "playpen"}},
	}
	if f.d.Config.Harness["glm"].Kind == "omp" {
		f.d.Config.Harness["glm"] = config.Harness{Kind: quota.KindClaude}
		f.d.Config.Account = map[string]config.Account{"claude": {ModelMinter: []string{"mint"}, GitHubMinter: []string{"mint"}}}
	}
	bin := t.TempDir()
	for _, program := range []string{"nix", "claude", "playpen"} {
		if err := exectest.WriteScript(filepath.Join(bin, program), "exit 0\n"); err != nil {
			t.Fatal(err)
		}
	}
	f.d.Host.Env = append(slices.Clone(f.d.Host.Env), "PATH="+command.PathOf(f.d.Host.Env)+string(filepath.ListSeparator)+bin)
	f.d.Config.Playpen.Command = cmp.Or(f.d.Config.Playpen.Command, "playpen")
	shirka := machinetest.New(nil)
	stocked(t, shirka, "/work")
	shirka.Client = rex.Client{Run: func(ctx context.Context, args ...string) ([]byte, error) {
		return f.d.Host.Rex.On("shirka").Run(ctx, args...) // as it is by then
	}}
	f.d.Machines = map[string]machine.Machine{"shirka": shirka}
	f.d.Config.Dispatch.NeedsLabelPrefix = config.DefaultNeedsLabelPrefix
	p := f.d.Config.Projects.Repos["o/r"]
	p.Pool, p.Isolation = []string{"shirka", "ash"}, []string{config.KindHost}
	f.d.Config.Projects.Repos["o/r"] = p
	issues := trackertest.New(t)
	for _, n := range []int{1, 2, 11} {
		issues.Add(tracker.Issue{Ref: tracker.Ref{Repo: "o/r", N: n}, Title: "t"})
	}
	issues.Add(tracker.Issue{Ref: tracker.Ref{Repo: "o/r", N: 11}, Title: "t", Labels: labels})
	f.d.Tracker = issues
	var mu sync.Mutex
	n := 0
	run := f.d.Host.Rex.Run
	f.d.Host.Rex.Run = func(ctx context.Context, args ...string) ([]byte, error) {
		if slices.Contains(args, "shirka") {
			mu.Lock()
			n++
			mu.Unlock()
		}
		return run(ctx, args...)
	}
	return func() int { mu.Lock(); defer mu.Unlock(); return n }
}

// isolated gives o/r that pool, and has it accept those isolations.
func (f *fixture) isolated(pool []string, isolation ...string) {
	p := f.d.Config.Projects.Repos["o/r"]
	p.Pool, p.Isolation = pool, isolation
	f.d.Config.Projects.Repos["o/r"] = p
}

// A project with an identity goes to the machine of its pool that sandboxes it, not to a bare one before
// it, and waits for that one when it is full.
func TestFreshIdentityTakesTheSandboxedMachine(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.inEnvironment(t)
	asked := f.pooled(t)
	f.isolated([]string{"shirka", "ash"}, config.KindHost, config.KindPlaypen)
	f.identified(t)
	f.members(t)
	f.running(t, "r-1")
	f.machine("ash", func(m *config.Machine) { m.Max = 1 })
	before := f.records(t)
	if _, err := f.d.Dispatch(t.Context(), date, ref(t, "o/r#11"), Fresh, ""); !errors.Is(err, ErrBusy) || f.records(t) != before {
		t.Errorf("err %v, want a wait for ash", err)
	}
	f.machine("ash", func(m *config.Machine) { m.Max = 2 })
	if _, err := f.d.Dispatch(t.Context(), date, ref(t, "o/r#11"), Fresh, ""); err != nil {
		t.Fatal(err)
	}
	if r := f.rec(t, "r-11"); r.Machine != "ash" || r.Environment != environment.BySandbox || asked() != 0 {
		t.Errorf("on machine %q in %q, shirka asked %d times", r.Machine, r.Environment, asked())
	}
}

// The refusal of an unsandboxed run is said only when the bare host would have done.
func TestFreshIdentityRefusalSaysWhatWouldHelp(t *testing.T) {
	t.Parallel()
	for label, said := range map[string]bool{"needs:linux": true, "needs:x86_64": false} {
		f := newFixture(t)
		f.pooled(t, label)
		f.isolated([]string{"shirka", "ash"}, config.KindPlaypen, config.KindHost)
		f.identified(t)
		_, err := f.d.Dispatch(t.Context(), date, ref(t, "o/r#11"), Fresh, "")
		if err == nil || !strings.Contains(err.Error(), "no machine of its pool can take it") || strings.Contains(err.Error(), "unsandboxed agent") != said {
			t.Errorf("%s: err %v, want the identity said: %v", label, err, said)
		}
	}
}

// stocked gives m nix, /bin/sh and the directory root.
func stocked(t *testing.T, m *machinetest.Fake, root string) {
	t.Helper()
	m.Path = "/bin"
	m.Mkdir("/bin")
	m.Mkdir(root)
	for _, p := range []string{"/bin/nix", "/bin/sh"} {
		if err := m.WriteFile(t.Context(), p, nil, 0o755); err != nil {
			t.Fatal(err)
		}
	}
}

// goesThere reports whether err is that of a dispatch that chose shirka.
func goesThere(err error) bool {
	return err != nil && !errors.Is(err, ErrBusy) && strings.Contains(err.Error(), "no environment to start its agent in")
}

// silence has shirka's server answer nothing.
func (f *fixture) silence() {
	run := f.d.Host.Rex.Run
	f.d.Host.Rex.Run = func(ctx context.Context, args ...string) ([]byte, error) {
		if slices.Contains(args, "shirka") {
			return nil, errors.New("no route to host")
		}
		return run(ctx, args...)
	}
}

func (f *fixture) machine(name string, edit func(*config.Machine)) {
	m := f.d.Config.Machine[name]
	edit(&m)
	f.d.Config.Machine[name] = m
}

// An issue's label sends its run to the machine of the pool that has what it names, which the record
// keeps, and the others are not even asked.
func TestFreshGoesWhereItsLabelNeeds(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	asked := f.pooled(t, "Needs:macOS", "needs-info")
	if _, err := f.d.Dispatch(t.Context(), date, ref(t, "o/r#11"), Fresh, ""); err != nil {
		t.Fatal(err)
	}
	if r := f.rec(t, "r-11"); r.Machine != "ash" || r.Environment != environment.None || r.State != note.InProgress {
		t.Errorf("record %s on machine %q in %q", r.State, r.Machine, r.Environment)
	}
	if n := asked(); n != 0 {
		t.Errorf("shirka, which has no macos, was asked %d times", n)
	}

	f = newFixture(t)
	f.pooled(t, "needs:linux")
	_, err := f.d.Dispatch(t.Context(), date, ref(t, "o/r#11"), Fresh, "")
	if !goesThere(err) || f.started() || f.records(t) != f.initial {
		t.Errorf("err %v, started %v", err, f.started())
	}
}

// What no machine of the pool has is a failure and no wait, and so is a need that cannot be read.
func TestFreshNoMachineHasIt(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		label string
		spoil func(*fixture)
		want  string
	}{
		"a need of none": {"needs:agy", func(*fixture) {}, "shirka lacks agy in host; ash lacks agy in host"},
		"labels unread":  {"", func(f *fixture) { f.d.Tracker = nil }, "what it needs of a machine is not known"},
		"an isolation of none": {"", func(f *fixture) {
			p := f.d.Config.Projects.Repos["o/r"]
			p.Pool, p.Isolation = []string{"shirka"}, []string{config.KindPlaypen}
			f.d.Config.Projects.Repos["o/r"] = p
		}, "shirka does not offer playpen"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			f.pooled(t, c.label)
			c.spoil(f)
			_, err := f.d.Dispatch(t.Context(), date, ref(t, "o/r#11"), Fresh, "")
			if err == nil || errors.Is(err, ErrBusy) || strings.Contains(err.Error(), vocab.MachinesBusy) || !strings.Contains(err.Error(), c.want) || f.started() {
				t.Errorf("err %v, started %v", err, f.started())
			}
		})
	}
}

// A batch needs what each of its members does that is not finished.
func TestFreshBatchNeeds(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.pooled(t)
	f.members(t)
	f.d.Tracker.(*trackertest.Fake).Add(tracker.Issue{Ref: tracker.Ref{Repo: "o/r", N: 2}, Labels: []string{"needs:macos"}})
	f.d.Tracker.(*trackertest.Fake).Add(tracker.Issue{Ref: tracker.Ref{Repo: "o/r", N: 1}, Labels: []string{"needs:linux"}})
	f.set(t, "r-1", func(r *record.Record) { r.State = note.Done }) // finished: its needs are no longer the batch's
	f.set(t, "batch", func(r *record.Record) { r.State = note.InReview })
	if _, err := f.d.DispatchItem(t.Context(), date, "batch", Fresh, ""); err != nil {
		t.Fatal(err)
	}
	if r := f.rec(t, "batch"); r.Machine != "ash" {
		t.Errorf("on machine %q", r.Machine)
	}
}

// A machine that is full or does not answer is passed over; with no other the dispatch waits, with the
// text bosun tells from a failure, the runs in the way named and nothing made. An environment's own cap
// is not read.
func TestFreshMachinesBusy(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.pooled(t)
	f.names(config.Environment{Kind: config.KindHost, Max: 1})
	f.members(t)
	f.running(t, "r-1")
	f.machine("ash", func(m *config.Machine) { m.Max = 1 })
	before := f.records(t)
	if _, err := f.d.Dispatch(t.Context(), date, ref(t, "o/r#11"), Fresh, ""); !goesThere(err) {
		t.Errorf("err %v, want the full one passed over for shirka", err)
	}
	f.silence()
	_, err := f.d.Dispatch(t.Context(), date, ref(t, "o/r#11"), Fresh, "")
	if !errors.Is(err, ErrBusy) || !strings.Contains(err.Error(), vocab.MachinesBusy+": ash is at its cap (1/1): ^r-1; shirka does not answer") ||
		strings.Contains(err.Error(), vocab.EnvironmentFull) || strings.Contains(err.Error(), vocab.Refused) {
		t.Errorf("err %v, want a wait", err)
	}
	if f.started() || f.records(t) != before {
		t.Errorf("something was made; rex writes %q", f.rex.Writes())
	}
	f.machine("ash", func(m *config.Machine) { m.Max = 2 })
	if _, err := f.d.Dispatch(t.Context(), date, ref(t, "o/r#11"), Fresh, ""); err != nil {
		t.Errorf("with a place free, shirka passed over: %v", err)
	}
	if r := f.rec(t, "r-11"); r.Machine != "ash" || r.Environment != "box" {
		t.Errorf("on machine %q in %q", r.Machine, r.Environment)
	}
}

// isolatedIn makes record id a run at work on ash, claimed in the environment called claimed.
func (f *fixture) isolatedIn(t *testing.T, id, claimed string) {
	t.Helper()
	f.running(t, id)
	f.set(t, id, func(r *record.Record) { r.Environment, r.Machine = claimed, "ash" })
}

// A machine whose cap for the kind a run would get is reached is full for it, and the run takes neither the next
// isolation its project accepts nor anything made: it goes to another machine, or waits. The machine
// takes runs of its other kinds meanwhile.
func TestFreshKindCap(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.inEnvironment(t)
	f.pooled(t)
	f.d.Config.Account = minted // so that shirka can take it
	f.members(t)
	f.isolatedIn(t, "r-1", environment.None)
	f.machine("ash", func(m *config.Machine) { m.MaxBy = map[string]int{config.KindHost: 1} })
	f.isolated([]string{"ash"}, config.KindHost, config.KindPlaypen)
	before := f.records(t)
	_, err := f.d.Dispatch(t.Context(), date, ref(t, "o/r#11"), Fresh, "")
	if !errors.Is(err, ErrBusy) || !strings.Contains(err.Error(), vocab.MachinesBusy+": ash is at its cap for host (1/1): ^r-1") || f.started() || f.records(t) != before {
		t.Errorf("err %v, started %v, want a wait", err, f.started())
	}
	f.isolated([]string{"ash", "shirka"}, config.KindHost, config.KindPlaypen)
	if _, err := f.d.Dispatch(t.Context(), date, ref(t, "o/r#11"), Fresh, ""); errors.Is(err, ErrBusy) || err == nil || !strings.Contains(err.Error(), "on machine shirka: ") {
		t.Errorf("err %v, want it to go to shirka", err)
	}
	f.isolated([]string{"ash"}, config.KindPlaypen)
	if _, err := f.d.Dispatch(t.Context(), date, ref(t, "o/r#11"), Fresh, ""); err != nil {
		t.Fatalf("of another kind: %v", err)
	}
	if r := f.rec(t, "r-11"); r.Machine != "ash" || r.Environment != environment.BySandbox {
		t.Errorf("on %q in %q", r.Machine, r.Environment)
	}
}

// When the harness alone says how a run is isolated, that kind's cap holds all the same.
func TestFreshKindCapByHarness(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.inEnvironment(t)
	f.pooled(t)
	f.members(t)
	f.isolated([]string{"ash"})
	f.isolatedIn(t, "r-1", environment.BySandbox)
	f.machine("ash", func(m *config.Machine) { m.MaxBy = map[string]int{config.KindPlaypen: 1} })
	before := f.records(t)
	_, err := f.d.Dispatch(t.Context(), date, ref(t, "o/r#11"), Fresh, "")
	if !errors.Is(err, ErrBusy) || !strings.Contains(err.Error(), "ash is at its cap for playpen (1/1): ^r-1") || f.started() || f.records(t) != before {
		t.Errorf("err %v, started %v, want a wait", err, f.started())
	}
	f.isolatedIn(t, "r-1", environment.None)
	if _, err := f.d.Dispatch(t.Context(), date, ref(t, "o/r#11"), Fresh, ""); err != nil {
		t.Errorf("with the place free: %v", err)
	}
}

// A run on another machine's host that is under review holds a place of this machine's playpens, over their
// cap or not, and a stage or a run sent back is not refused at a kind's cap.
func TestKindCapHoldsBackFreshRunsAlone(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	env := f.inEnvironment(t)
	f.pooled(t)
	f.members(t)
	f.isolated([]string{"ash"}, config.KindPlaypen)
	if _, err := f.d.Dispatch(t.Context(), date, ref(t, "o/r#11"), Fresh, ""); err != nil {
		t.Fatal(err)
	}
	f.set(t, "r-11", func(r *record.Record) {
		r.State, r.Phase, r.Gate, r.Summary = note.Waiting, record.PhaseRefused, "size", record.RefusedPrefix+" size: too large"
	})
	f.machine("ash", func(m *config.Machine) { m.MaxBy = map[string]int{config.KindPlaypen: 1} })
	f.isolatedIn(t, "r-1", environment.None)
	f.set(t, "r-1", func(r *record.Record) { r.Machine, r.Phase, r.Stage = "shirka", record.PhaseReview, record.StageReview })
	if _, err := f.d.DispatchItem(t.Context(), date, "r-2", Fresh, ""); !errors.Is(err, ErrBusy) || !strings.Contains(err.Error(), "ash is at its cap for playpen (1/1): ^r-1") {
		t.Errorf("err %v, want the reviewer counted", err)
	}
	// Nor does it wait for a dispatch that holds the machine for its count.
	unlock, err := f.d.Engine.LockMachine(t.Context(), "ash")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	_, err = f.d.SendBack(ctx, date, "r-11")
	unlock()
	if err != nil {
		t.Errorf("sent back: %v", err)
	}
	f.isolatedIn(t, "r-2", environment.BySandbox)
	ws, n := f.rec(t, "r-2").WS, len(env.Prepared())
	write(t, filepath.Join(ws, "a.txt"), "a\n")
	if _, err := f.d.Review(t.Context(), ReviewRun{ID: "r-2", Repo: "o/r", WS: ws, Environment: environment.BySandbox, Prompt: "Judge it."}); err != nil || len(env.Prepared()) != n+1 {
		t.Errorf("a reviewer at the cap: %v", err)
	}
}

// How a run holds its place: as it was claimed, by its harness when its record does not say, in a playpen
// for a reviewer, and in no known way once its environment is gone.
func TestIsolatedAs(t *testing.T) {
	t.Parallel()
	cfg := config.Config{Environment: map[string]config.Environment{"guest": {Kind: config.KindVM}},
		Harness: map[string]config.Harness{"boxed": {Sandbox: config.SandboxPlaypen}}}
	for _, c := range []struct {
		claimed, harness string
		phase            record.Phase
		want             string
	}{
		{"guest", "boxed", record.PhaseWorking, config.KindVM}, {"guest", "", record.PhaseReview, config.KindPlaypen},
		{environment.BySandbox, "", "", config.KindPlaypen}, {environment.None, "boxed", "", config.KindHost},
		{"", "boxed", "", config.KindPlaypen}, {"", "", "", config.KindHost}, {"gone", "", "", ""},
	} {
		r := &record.Record{AgentRun: record.AgentRun{WS: "/ws/o/r/issue-1", Environment: c.claimed, Harness: c.harness, Phase: c.phase}}
		if got := isolatedAs(cfg, r); got != c.want {
			t.Errorf("%+v: %q", c, got)
		}
	}
}

// Whose places the runs hold: a run its own machine's, a reviewer this one's.
func TestWorksOn(t *testing.T) {
	t.Parallel()
	cfg := config.Config{Machine: map[string]config.Machine{"ash": {}, "shirka": {Rex: "shirka"}}}
	for _, c := range []struct {
		machine string
		phase   record.Phase
		want    string
	}{
		{"shirka", record.PhaseWorking, "shirka"}, {"shirka", record.PhaseReview, "ash"}, {"", record.PhaseWorking, "ash"},
		{"renamed", record.PhaseWorking, "ash"},
	} {
		if got := worksOn(cfg, &record.Record{AgentRun: record.AgentRun{WS: "/ws/o/r/issue-1", Machine: c.machine, Phase: c.phase}}); got != c.want {
			t.Errorf("a run on %q in phase %s holds a place of %q, want %q", c.machine, c.phase, got, c.want)
		}
	}
}

// Two dispatches at once never take the last place of a machine together, nor that of a kind on one with no
// other cap, whether the project or the harness says the kind.
func TestFreshMachineCapRace(t *testing.T) {
	t.Parallel()
	host := map[string]int{config.KindHost: 1}
	for name, c := range map[string]struct {
		max        int
		by         map[string]int
		isolations []string
	}{
		"in all": {1, nil, []string{config.KindHost}}, "of a kind": {0, host, []string{config.KindHost}}, "of the harness's kind": {0, host, nil},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			f.pooled(t)
			f.isolated([]string{"ash"}, c.isolations...)
			f.machine("ash", func(m *config.Machine) { m.Max, m.MaxBy = c.max, c.by })
			var wg sync.WaitGroup
			errs := make([]error, 2)
			for i, id := range []string{"r-11", "batch"} {
				wg.Go(func() { _, errs[i] = f.d.DispatchItem(t.Context(), date, id, Fresh, "") })
			}
			wg.Wait()
			if (errs[0] == nil) == (errs[1] == nil) || !errors.Is(errors.Join(errs...), ErrBusy) {
				t.Errorf("errors %v, want one refused at the cap", errs)
			}
		})
	}
}

// A record with a checkout goes back to the machine that has it, a freer one there or not, in the pool
// still or not, and nowhere else when that one can no longer take it.
func TestFreshStaysWithItsCheckout(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	asked := f.pooled(t)
	f.machine("ash", func(m *config.Machine) { m.Max = 1 })
	f.set(t, "r-11", func(r *record.Record) { r.WorkIn(filepath.Join(f.root, "o", "r", "issue-11")) }) // from before the key
	if _, err := f.d.Dispatch(t.Context(), date, ref(t, "o/r#11"), Fresh, ""); err != nil || asked() != 0 {
		t.Fatalf("%v, shirka asked %d times", err, asked())
	}
	f.set(t, "r-11", func(r *record.Record) { r.State = note.InReview })
	p := f.d.Config.Projects.Repos["o/r"]
	p.Pool = []string{"shirka"}
	f.d.Config.Projects.Repos["o/r"] = p
	if _, err := f.d.Dispatch(t.Context(), date, ref(t, "o/r#11"), Fresh, ""); err != nil || asked() != 0 {
		t.Errorf("out of the pool: %v, shirka asked %d times", err, asked())
	}
	f.set(t, "r-11", func(r *record.Record) { r.State = note.InReview })
	f.machine("ash", func(m *config.Machine) { m.Capabilities = []string{"macos"} })
	if _, err := f.d.Dispatch(t.Context(), date, ref(t, "o/r#11"), Fresh, ""); err == nil || errors.Is(err, ErrBusy) ||
		!strings.Contains(err.Error(), "it goes on where its checkout is: ") || !strings.Contains(err.Error(), "ash does not offer host") || asked() != 0 {
		t.Errorf("err %v, want it refused", err)
	}
}

// A record left on another machine goes back there or nowhere, whatever its project says since: with no
// pool, no isolation and no table that is this machine too.
func TestFreshNeverLeavesItsMachine(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		drop string
		want string
	}{
		"the machine is there": {"ash", ErrElsewhere.Error()},
		"no machine at all":    {"shirka", `its run is on machine "shirka", and the configuration has no [machine.shirka]`},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			f.pooled(t)
			delete(f.d.Config.Machine, "ash")
			delete(f.d.Config.Machine, c.drop)
			p := f.d.Config.Projects.Repos["o/r"]
			p.Pool, p.Isolation = nil, nil
			f.d.Config.Projects.Repos["o/r"] = p
			f.set(t, "r-11", func(r *record.Record) {
				r.WorkIn(filepath.Join(f.root, "o", "r", "issue-11"))
				r.Machine = "shirka"
			})
			_, err := f.d.Dispatch(t.Context(), date, ref(t, "o/r#11"), Fresh, "")
			if err == nil || !strings.Contains(err.Error(), c.want) || f.started() || f.rec(t, "r-11").Machine != "shirka" {
				t.Errorf("err %v, started %v, on %q", err, f.started(), f.rec(t, "r-11").Machine)
			}
		})
	}
}

// A run starts only on a harness its machine declares: another channel of its tier is taken, and with
// none there the machine cannot take it.
func TestFreshOnADeclaredHarness(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.pooled(t, "needs:macos")
	glm := f.d.Config.Harness["glm"]
	f.d.Config.Harness = map[string]config.Harness{"glm": glm, "other": glm}
	f.d.Config.Models = []config.Model{{Name: "m", Channels: []config.Channel{{Harness: "glm"}, {Harness: "other"}}}}
	f.d.Config.TierMinimum = map[string]string{config.DefaultTier: "m"}
	f.machine("ash", func(m *config.Machine) { m.Capabilities = append(m.Capabilities, "other") })
	if _, err := f.d.Dispatch(t.Context(), date, ref(t, "o/r#11"), Fresh, ""); err != nil {
		t.Fatal(err)
	}
	if r := f.rec(t, "r-11"); r.Harness != "other" {
		t.Errorf("on harness %q", r.Harness)
	}
	f.set(t, "r-11", func(r *record.Record) { r.State = note.InReview })
	f.d.Config.Models[0].Channels = f.d.Config.Models[0].Channels[:1]
	if _, err := f.d.Dispatch(t.Context(), date, ref(t, "o/r#11"), Fresh, ""); err == nil || errors.Is(err, ErrBusy) ||
		!strings.Contains(err.Error(), "ash has no harness the run may start on in host") {
		t.Errorf("err %v", err)
	}
}

// The choice is made on the runs as they are under the locks: a machine that filled up while the others
// were asked is passed over for another, and one that is chosen is held alone.
func TestPlaceChoosesUnderTheLocks(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.pooled(t)
	f.members(t)
	f.machine("ash", func(m *config.Machine) { m.Max = 2 })
	f.machine("shirka", func(m *config.Machine) { m.Max = 1 })
	j := job{repo: "o/r", rec: f.rec(t, "r-11")}
	free := func(name string) bool {
		ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
		defer cancel()
		unlock, err := f.d.Engine.LockMachine(ctx, name)
		if err == nil {
			unlock()
		}
		return err == nil
	}

	at, err := f.d.place(t.Context(), j, "")
	if err != nil || at.machine != "ash" {
		t.Fatalf("placed on %q: %v", at.machine, err)
	}
	if free("ash") || !free("shirka") {
		t.Error("the chosen machine is not held, or the other is")
	}
	at.release()
	if !free("ash") {
		t.Error("the chosen machine is held once released")
	}

	run := f.d.Host.Rex.Run
	var once sync.Once
	f.d.Host.Rex.Run = func(ctx context.Context, args ...string) ([]byte, error) {
		if slices.Contains(args, "shirka") {
			once.Do(func() { f.running(t, "r-1"); f.running(t, "r-2") })
		}
		return run(ctx, args...)
	}
	if at, err = f.d.place(t.Context(), j, ""); err != nil || at.machine != "shirka" {
		t.Fatalf("placed on %q: %v; want shirka chosen, as ash filled up meanwhile", at.machine, err)
	}
	if !free("ash") || free("shirka") {
		t.Error("the chosen machine is not held, or the other is")
	}
	at.release()
	p := f.d.Config.Projects.Repos["o/r"]
	p.Pool, p.Isolation = []string{"shirka"}, nil
	f.d.Config.Projects.Repos["o/r"] = p
	if _, err := f.d.place(t.Context(), j, ""); !errors.Is(err, ErrElsewhere) {
		t.Errorf("err %v, want a host nobody accepted refused", err)
	}
	if !free("ash") || !free("shirka") {
		t.Error("a refusal leaves a machine held")
	}
}

// Where a project's runs would be claimed, for bosun: what every machine that can take them gives, else
// the environment it names, or, of several, that of a run on this one. And whether they may be claimed in different ones,
// whatever names them.
func TestRunEnvironment(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.inEnvironment(t).SetAllows(environment.Allows{})
	f.pooled(t)
	cfg := f.d.Config
	cfg.Environment = map[string]config.Environment{"box": {Kind: config.KindPlaypen}, "open": {Kind: config.KindHost}, "guest": {Kind: config.KindVM}}
	cfg.Identity = map[string]identity.Identity{"work": {Name: "work"}}
	both := []string{config.KindPlaypen, config.KindHost}
	for name, c := range map[string]struct {
		p      config.Project
		want   string
		perRun bool
	}{
		"nothing says":        {config.Project{}, "", false},
		"playpen alone":       {config.Project{Isolation: both[:1]}, environment.BySandbox, false},
		"the host alone":      {config.Project{Isolation: both[1:]}, environment.None, false},
		"the host, for nix":   {config.Project{Isolation: both, Needs: []string{"nix"}}, environment.None, false},
		"a named playpen":     {config.Project{Isolation: both[:1], Environment: config.EnvironmentNames{"box"}}, "box", false},
		"one or the other":    {config.Project{Isolation: both, Pool: []string{"shirka", "ash"}}, "", true},
		"no machine takes it": {config.Project{Isolation: both, Needs: []string{"aarch64"}, Environment: config.EnvironmentNames{"box"}}, "box", false},
		"an identity's":       {config.Project{Isolation: both, Pool: []string{"shirka", "ash"}, Identity: new("work")}, environment.BySandbox, false},
		// shirka offers the host alone, and ash, this machine, both.
		"several, here":         {config.Project{Environment: config.EnvironmentNames{"open", "box"}}, "open", true},
		"several, by isolation": {config.Project{Environment: config.EnvironmentNames{"open", "box"}, Isolation: both}, "box", false},
		"several, for nix":      {config.Project{Environment: config.EnvironmentNames{"box", "open"}, Needs: []string{"nix"}}, "open", false},
		"several, by machine":   {config.Project{Environment: config.EnvironmentNames{"box", "open"}, Pool: []string{"shirka", "ash"}}, "box", true},
		"several, not here":     {config.Project{Environment: config.EnvironmentNames{"box", "open"}, Pool: []string{"shirka"}}, "open", false},
		// ash offers no vm but where the test says so, and a label or a tier may leave a guest for a playpen.
		"a vm not offered here":     {config.Project{Isolation: []string{config.KindVM, config.KindPlaypen}, Environment: config.EnvironmentNames{"guest"}}, environment.BySandbox, false},
		"the host before a playpen": {config.Project{Isolation: []string{config.KindHost, config.KindPlaypen}}, environment.None, true},
	} {
		cfg.Projects.Repos = map[string]config.Project{"o/r": c.p}
		if got := RunEnvironment(cfg, f.d.Environment, "o/r"); got != c.want {
			t.Errorf("%s: %q, want %q", name, got, c.want)
		}
		if got := EnvironmentPerRun(cfg, f.d.Environment, "o/r"); got != c.perRun {
			t.Errorf("%s: per run %v, want %v", name, got, c.perRun)
		}
	}
	guests := config.Project{Isolation: []string{config.KindVM, config.KindPlaypen}, Environment: config.EnvironmentNames{"guest"}}
	cfg.Projects.Repos = map[string]config.Project{"o/r": guests}
	ash := cfg.Machine["ash"]
	ash.Capabilities = append(slices.Clone(ash.Capabilities), config.KindVM)
	cfg.Machine = map[string]config.Machine{"ash": ash}
	if got := RunEnvironment(cfg, f.d.Environment, "o/r"); got != "guest" || !EnvironmentPerRun(cfg, f.d.Environment, "o/r") {
		t.Errorf("one named beside the default playpen: %q, want guest, and per run", got)
	}
	cfg.Machine = nil
	if EnvironmentPerRun(cfg, f.d.Environment, "o/r") {
		t.Error("per run with no machine configured, where no dispatch checks the environment")
	}
}

// A project that accepts only playpen is boxed by that alone, its harness's sandbox key or not, and one
// whose isolation its harness says is still held to its needs once that is known.
func TestFreshIsolation(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	env := f.inEnvironment(t)
	f.d.Config.Harness = map[string]config.Harness{"glm": {Kind: "claude"}}
	f.d.Config.Account = minted
	p := f.d.Config.Projects.Repos["o/r"]
	p.Isolation = []string{config.KindPlaypen}
	f.d.Config.Projects.Repos["o/r"] = p // no machine, no environment
	if _, err := f.d.Dispatch(t.Context(), date, ref(t, "o/r#11"), Fresh, ""); err != nil {
		t.Fatal(err)
	}
	if r := f.rec(t, "r-11"); r.Environment != environment.BySandbox || r.Machine != "" || len(env.Prepared()) != 1 {
		t.Errorf("in %q on %q, prepared %d", r.Environment, r.Machine, len(env.Prepared()))
	}

	f = newFixture(t)
	env = f.inEnvironment(t)
	env.SetAllows(environment.Allows{})
	f.pooled(t, "needs:nix", "needs:macos")
	p = f.d.Config.Projects.Repos["o/r"]
	p.Isolation = nil
	f.d.Config.Projects.Repos["o/r"] = p
	_, err := f.d.Dispatch(t.Context(), date, ref(t, "o/r#11"), Fresh, "")
	if err == nil || !strings.Contains(err.Error(), "on harness glm, ash lacks nix in playpen") || len(env.Prepared()) != 0 || f.records(t) != f.initial {
		t.Errorf("err %v, prepared %d", err, len(env.Prepared()))
	}
}

// A run sent back stays on its machine: it waits for that one's cap, and is refused when the
// configuration has it no longer.
func TestSendBackStaysOnItsMachine(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.sandboxed(t)
	f.pooled(t)
	p := f.d.Config.Projects.Repos["o/r"]
	p.Pool, p.Isolation = []string{"ash"}, []string{config.KindPlaypen}
	f.d.Config.Projects.Repos["o/r"] = p
	if _, err := f.d.Dispatch(t.Context(), date, ref(t, "o/r#11"), Fresh, ""); err != nil {
		t.Fatal(err)
	}
	p.Pool = []string{"shirka"} // moved since
	f.d.Config.Projects.Repos["o/r"] = p
	f.set(t, "r-11", func(r *record.Record) {
		r.State, r.Phase, r.Gate, r.Summary = note.Waiting, record.PhaseRefused, "size", record.RefusedPrefix+" size: too large"
	})
	f.members(t)
	f.running(t, "r-1")
	f.machine("ash", func(m *config.Machine) { m.Max = 1 })
	if _, err := f.d.SendBack(t.Context(), date, "r-11"); !errors.Is(err, ErrHomeBusy) || errors.Is(err, ErrBusy) {
		t.Errorf("err %v, want its machine full", err)
	}
	f.set(t, "r-11", func(r *record.Record) { r.Machine = "gone" })
	if _, err := f.d.SendBack(t.Context(), date, "r-11"); err == nil || !strings.Contains(err.Error(), "no [machine.gone]") {
		t.Errorf("err %v, want its machine missed", err)
	}
	f.set(t, "r-11", func(r *record.Record) { r.Machine = "ash" })
	f.machine("ash", func(m *config.Machine) { m.Max = 2 })
	if _, err := f.d.SendBack(t.Context(), date, "r-11"); err != nil {
		t.Fatal(err)
	}
	if r := f.rec(t, "r-11"); r.Machine != "ash" || r.Environment != environment.BySandbox {
		t.Errorf("on %q in %q", r.Machine, r.Environment)
	}
}

// An instruction that depends on the boundary is told for the isolation the run got, not for the first
// its project accepts: here the host, as playpen lacks nix.
func TestDispatchToldByTheIsolationChosen(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.inEnvironment(t).SetAllows(environment.Allows{})
	f.pooled(t, "needs:macos")
	p := f.d.Config.Projects.Repos["o/r"]
	p.Isolation, p.Needs = []string{config.KindPlaypen, config.KindHost}, []string{"nix"}
	f.d.Config.Projects.Repos["o/r"] = p
	var told []bool
	if _, err := f.d.DispatchTold(t.Context(), date, "r-11", func(sandboxed bool) string {
		told = append(told, sandboxed)
		return "Do it."
	}); err != nil {
		t.Fatal(err)
	}
	if r := f.rec(t, "r-11"); r.Environment != environment.None || !slices.Equal(told, []bool{false}) {
		t.Errorf("in %q, told %v", r.Environment, told)
	}
}

// The accounts a run may draw on are those that can work wherever its project's needs let it.
func TestRunAccounts(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.inEnvironment(t).SetAllows(environment.Allows{})
	cfg := f.d.Config
	cfg.Harness = map[string]config.Harness{"claude": {Kind: "claude"}, "omp": {Kind: "omp"}}
	cfg.Account = minted
	both := []string{config.KindPlaypen, config.KindHost}
	for _, c := range []struct {
		needs, isolation, want []string
	}{
		{nil, both, []string{"claude"}},
		{[]string{"nix"}, both, []string{"claude", "omp"}},
		{nil, []string{config.KindHost}, []string{"claude", "omp"}},
		{[]string{"nix"}, []string{config.KindPlaypen}, []string{"claude"}},
	} {
		cfg.Projects.Repos = map[string]config.Project{"o/r": {Needs: c.needs, Isolation: c.isolation}}
		if got := RunAccounts(cfg, f.d.Environment, "o/r"); !slices.Equal(got, c.want) {
			t.Errorf("needs %q in %q: accounts %q, want %q", c.needs, c.isolation, got, c.want)
		}
	}
	// With an identity, only those that can be sandboxed, when any can: with none its dispatch says so.
	cfg.Identity = map[string]identity.Identity{"work": {Name: "work"}}
	cfg.Projects.Repos = map[string]config.Project{"o/r": {Identity: new("work")}}
	for sandbox, want := range map[string][]string{config.SandboxPlaypen: {"claude"}, "": {"claude", "omp"}} {
		cfg.Harness = map[string]config.Harness{"claude": {Kind: "claude", Sandbox: sandbox}, "omp": {Kind: "omp"}}
		if got := RunAccounts(cfg, f.d.Environment, "o/r"); !slices.Equal(got, want) {
			t.Errorf("under an identity, with sandbox %q: accounts %q, want %q", sandbox, got, want)
		}
	}
}
