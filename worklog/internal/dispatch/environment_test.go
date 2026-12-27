package dispatch

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/firefly-engineering/quartermaster/internal/vocab"
	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/environment"
	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
)

// minted is an account that playpen can run a harness on.
var minted = map[string]config.Account{"claude": {ModelMinter: []string{"mint"}, GitHubMinter: []string{"mint"}}}

// A project that names a playpen environment never starts an agent outside it: a harness it cannot
// run is passed over for one it can, and with none left nothing starts.
func TestFreshNamedEnvironmentIsNeverUnboxed(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	env := f.inEnvironment(t)
	f.names(config.Environment{Kind: config.KindPlaypen})
	f.d.Config.Account = minted
	f.d.Config.Harness["plain"] = config.Harness{Kind: "omp"}
	f.d.Config.Models[0].Channels = []config.Channel{{Harness: "plain"}, {Harness: "glm"}}
	res, err := f.d.Dispatch(context.Background(), date, ref(t, "o/r#11"), Fresh, "")
	if err != nil {
		t.Fatal(err)
	}
	if res.Harness != "glm" || len(env.Prepared()) != 1 {
		t.Errorf("started on %s, prepared %+v", res.Harness, env.Prepared())
	}
	if r := f.rec(t, "r-11"); !Boxed(f.d.Config, r) {
		t.Errorf("record %+v is not boxed", r)
	}

	f = newFixture(t)
	env = f.inEnvironment(t)
	f.names(config.Environment{Kind: config.KindPlaypen}) // glm's account has no minters
	_, err = f.d.Dispatch(context.Background(), date, ref(t, "o/r#11"), Fresh, "")
	if err == nil || !strings.Contains(err.Error(), "a sandboxed channel") || f.started() || len(env.Prepared()) != 0 {
		t.Errorf("err %v, prepared %+v, rex writes %q", err, env.Prepared(), f.rex.Writes())
	}
}

// The host environment is the project's choice over its harness's sandbox key: the agent starts
// with no boundary, with none of the sandbox's arguments.
func TestFreshHostEnvironment(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	env := f.inEnvironment(t)
	f.names(config.Environment{Kind: config.KindHost})
	f.d.Config.Harness["glm"] = config.Harness{Kind: "claude", Sandbox: config.SandboxPlaypen, SandboxArgs: []string{"--boxed"}}
	f.d.Config.Projects.Wildcards["o"] = config.Project{Environment: "box", Needs: []string{environment.NeedNix}}
	if _, err := f.d.Dispatch(context.Background(), date, ref(t, "o/r#11"), Fresh, ""); err != nil {
		t.Fatal(err)
	}
	if w := f.rex.Writes(); len(env.Prepared()) != 0 || !strings.Contains(w, "paste w1/p9 claude --session-id ") || strings.Contains(w, "--boxed") ||
		!strings.Contains(w, "publish it") {
		t.Errorf("prepared %+v, rex writes:\n%s", env.Prepared(), w)
	}
}

// What an environment cannot give is refused before anything is made: a kind that is not built, and
// a need it does not allow, by the environment the project names or by its harness's sandbox.
func TestFreshUnfitEnvironment(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		set  func(*fixture)
		want string
	}{
		"vm": {func(f *fixture) { f.names(config.Environment{Kind: config.KindVM}) },
			`environment "box" is of kind "vm", which is not built yet (https://github.com/firefly-engineering/quartermaster/issues/676)`},
		"nix in playpen": {func(f *fixture) {
			f.names(config.Environment{Kind: config.KindPlaypen, Max: 1})
			f.d.Config.Projects.Wildcards["o"] = config.Project{Environment: "box", Needs: []string{environment.NeedNix}}
		}, `projects."o/r" needs nix, which its environment "box", of kind playpen, does not allow`},
		"nix by the sandbox key": {func(f *fixture) {
			f.d.Config.Projects.Wildcards = map[string]config.Project{"o": {Needs: []string{environment.NeedNix}}}
		}, `projects."o/r" needs nix, which the sandbox of harness glm does not allow`},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			f.sandboxed(t)
			tc.set(f)
			_, err := f.d.Dispatch(context.Background(), date, ref(t, "o/r#11"), Fresh, "")
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("err %v, want %q", err, tc.want)
			}
			if f.started() || f.records(t) != f.initial || !missing(filepath.Join(f.root, "o", "r", "issue-11")) {
				t.Errorf("something was made; rex writes %q", f.rex.Writes())
			}
		})
	}
}

// running makes record id one with a fresh dispatch's agent running, in a checkout of o/r.
func (f *fixture) running(t *testing.T, id string) {
	t.Helper()
	f.set(t, id, func(r *record.Record) {
		r.StartRun()
		r.State = note.InProgress
		r.WorkIn(filepath.Join(f.root, "o", "r", id))
	})
}

// A dispatch into an environment at its cap is refused, with nothing made and the text bosun tells
// from a failure; the runs of another project's environment, and one with no agent running, take
// no place, and a later stage of a run already in is not refused.
func TestFreshEnvironmentCap(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	env := f.inEnvironment(t)
	f.names(config.Environment{Kind: config.KindPlaypen, Max: 2})
	f.d.Config.Account = minted
	f.members(t) // for records to run
	f.running(t, "r-1")
	f.running(t, "r-2")
	before := f.records(t)
	_, err := f.d.Dispatch(context.Background(), date, ref(t, "o/r#11"), Fresh, "")
	if !errors.Is(err, ErrFull) || !strings.Contains(err.Error(), vocab.EnvironmentFull) || strings.Contains(err.Error(), vocab.Refused) ||
		!strings.Contains(err.Error(), `environment "box" is at its cap (2/2): ^r-1, ^r-2`) {
		t.Fatalf("err %v, want the cap", err)
	}
	if f.started() || f.records(t) != before || !missing(filepath.Join(f.root, "o", "r", "issue-11")) {
		t.Errorf("something was made; rex writes %q", f.rex.Writes())
	}

	ws := filepath.Join(f.root, "o", "r", "r-1")
	write(t, filepath.Join(ws, "a.txt"), "a\n")
	if _, err := f.d.Stage(context.Background(), StageRun{ID: "r-1", Repo: "o/r", WS: ws, Prompt: "Answer it."}); err != nil || len(env.Prepared()) != 1 {
		t.Errorf("a stage of a run already in: %v", err)
	}

	f.set(t, "r-1", func(r *record.Record) { r.Phase = record.PhaseAwaiting })
	f.set(t, "r-2", func(r *record.Record) { r.WorkIn(filepath.Join(f.root, "x", "y", "r-2")) })
	f.d.Config.Environment["box"] = config.Environment{Kind: config.KindPlaypen, Max: 1}
	if _, err := f.d.Dispatch(context.Background(), date, ref(t, "o/r#11"), Fresh, ""); err != nil {
		t.Errorf("with a place free: %v", err)
	}
}

// Two dispatches at once never take the last place of an environment together.
func TestFreshEnvironmentCapRace(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.names(config.Environment{Kind: config.KindHost, Max: 1})
	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i, id := range []string{"r-11", "batch"} {
		wg.Go(func() { _, errs[i] = f.d.DispatchItem(context.Background(), date, id, Fresh, "") })
	}
	wg.Wait()
	if (errs[0] == nil) == (errs[1] == nil) || !errors.Is(errors.Join(errs...), ErrFull) {
		t.Errorf("errors %v, want one refused at the cap", errs)
	}
}

// The cap's lock is its environment's alone: a refresh that settles or publishes a run, of any
// project, holds back no dispatch, nor does a dispatch into another environment.
func TestFreshEnvironmentCapWaitsForNoRun(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.names(config.Environment{Kind: config.KindHost, Max: 1})
	settling, err := f.d.Engine.LockRun(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer settling()
	elsewhere, err := f.d.Engine.LockEnvironment(t.Context(), "other")
	if err != nil {
		t.Fatal(err)
	}
	defer elsewhere()
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	if _, err := f.d.Dispatch(ctx, date, ref(t, "o/r#11"), Fresh, ""); err != nil {
		t.Fatal(err)
	}
}

// A record that another run took and left while the dispatch waited for the cap's lock is refused:
// what the dispatch read of it, its checkout above all, is no longer so.
func TestAdmitRefusesAChangedRecord(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.names(config.Environment{Kind: config.KindHost, Max: 1})
	read := f.rec(t, "r-11")
	f.set(t, "r-11", func(r *record.Record) { r.WorkIn(filepath.Join(f.root, "o", "r", "issue-11-rework")) })
	if _, err := f.d.admit(context.Background(), "o/r", read); err == nil || !strings.Contains(err.Error(), "changed meanwhile") {
		t.Errorf("err %v", err)
	}
	release, err := f.d.admit(context.Background(), "o/r", f.rec(t, "r-11")) // the refusal let go of the lock
	if err != nil {
		t.Fatal(err)
	}
	release()
}
