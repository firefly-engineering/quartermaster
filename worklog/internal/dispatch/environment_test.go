package dispatch

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/firefly-engineering/quartermaster/internal/rex"
	"github.com/firefly-engineering/quartermaster/internal/rex/rextest"
	"github.com/firefly-engineering/quartermaster/internal/vocab"
	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/environment"
	"github.com/firefly-engineering/quartermaster/worklog/internal/environment/environmenttest"
	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
	"github.com/firefly-engineering/quartermaster/worklog/internal/publish"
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

// The default environment boxes a project that no table covers, on a harness with no sandbox key, and the
// record keeps its name.
func TestFreshDefaultEnvironment(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	env := f.inEnvironment(t)
	f.names(config.Environment{Kind: config.KindPlaypen})
	f.d.Config.Account = minted
	f.d.Config.Projects.Wildcards, f.d.Config.Projects.Environment = nil, config.EnvironmentNames{"box"}
	if _, err := f.d.Dispatch(context.Background(), date, ref(t, "o/r#11"), Fresh, ""); err != nil {
		t.Fatal(err)
	}
	if r := f.rec(t, "r-11"); len(env.Prepared()) != 1 || r.Environment != "box" || !Boxed(f.d.Config, r) {
		t.Errorf("prepared %+v, record %+v", env.Prepared(), r)
	}
}

// `config check` looks at a repo that no table covers too, once a default environment says where it works.
func TestCheckDefaultEnvironment(t *testing.T) {
	t.Parallel()
	cfg := config.Config{
		Account:     minted,
		Harness:     map[string]config.Harness{"claude": {Kind: "claude"}},
		Models:      []config.Model{{Name: "m", Channels: []config.Channel{{Harness: "claude"}}}},
		TierMinimum: map[string]string{config.DefaultTier: "m"},
		Environment: map[string]config.Environment{"box": {Kind: config.KindPlaypen}},
		Machine:     map[string]config.Machine{"ash": {Capabilities: []string{"host"}}}, // offers no playpen
	}
	if errs := CheckEnvironments(cfg, nil); len(errs) != 0 {
		t.Errorf("with no default: %v", errs)
	}
	cfg.Projects.Environment = config.EnvironmentNames{"box"}
	if errs := CheckEnvironments(cfg, nil); len(errs) != 1 || !strings.Contains(errs[0].Error(), `no [projects] table covers ("*/*" here), in the default environment "box": `) {
		t.Errorf("errors %v", errs)
	}
	cfg.Machine["ash"] = config.Machine{Capabilities: []string{"playpen"}}
	if errs := CheckEnvironments(cfg, nil); len(errs) != 0 {
		t.Errorf("on a machine that offers it: %v", errs)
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
	f.d.Config.Projects.Wildcards["o"] = config.Project{Environment: config.EnvironmentNames{"box"}, Needs: []string{environment.NeedNix}}
	if _, err := f.d.Dispatch(context.Background(), date, ref(t, "o/r#11"), Fresh, ""); err != nil {
		t.Fatal(err)
	}
	if w := f.rex.Writes(); len(env.Prepared()) != 0 || !strings.Contains(w, "paste w1/p9 claude --session-id ") || strings.Contains(w, "--boxed") ||
		!strings.Contains(w, "publish it") {
		t.Errorf("prepared %+v, rex writes:\n%s", env.Prepared(), w)
	}
}

// What an environment cannot give is refused before anything is made:
// a need it does not allow, by the environment the project names or by its harness's sandbox.
func TestFreshUnfitEnvironment(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		set  func(*fixture)
		want string
	}{
		"nix in playpen": {func(f *fixture) {
			f.names(config.Environment{Kind: config.KindPlaypen, Max: 1})
			f.d.Config.Projects.Wildcards["o"] = config.Project{Environment: config.EnvironmentNames{"box"}, Needs: []string{environment.NeedNix}}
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

// apart has o/r's runs work in own, a fake of an environment of kind, and be reviewed in another fake,
// on a harness with no sandbox key.
func (f *fixture) apart(t *testing.T, kind string) (own, reviewer *environmenttest.Fake) {
	t.Helper()
	reviewer, own = f.inEnvironment(t), environmenttest.New(t)
	f.names(config.Environment{Kind: kind})
	f.d.Config.Account = minted
	f.d.Environment = environment.Set{Default: reviewer, ByName: map[string]environment.Environment{"box": own},
		Name: func(string, string) string { return "box" }, Reviews: f.d.Config.ReviewEnvironment}
	return own, reviewer
}

// A review is preflighted and prepared in its reviewer's environment alone, whatever the
// implementer's, which may host none, and on a channel playpen can run.
func TestReviewInItsReviewersEnvironment(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{config.KindVM, config.KindHost} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			own, reviewer := f.apart(t, kind)
			own.Lack("glm", []string{"no reviewer here"}, nil)
			own.Fail(errors.New("no reviewer here"))
			f.d.Config.Harness["plain"] = config.Harness{Kind: "omp"}
			f.d.Config.Models[0].Channels = []config.Channel{{Harness: "plain"}, {Harness: "glm"}}
			run := ReviewRun{ID: "r-11", Repo: "o/r", WS: filepath.Join(f.root, "o", "r", "issue-11"), Prompt: "Judge it."}

			reviewer.Lack("glm", []string{"no nix"}, nil)
			if _, err := f.d.Review(t.Context(), run); err == nil || !strings.Contains(err.Error(), "no nix") || f.started() {
				t.Fatalf("err %v, want the reviewer's preflight; rex writes %q", err, f.rex.Writes())
			}
			reviewer.Lack("glm", nil, nil)
			if _, err := f.d.Review(t.Context(), run); err != nil {
				t.Fatal(err)
			}
			if got := reviewer.Prepared(); len(got) != 1 || !got[0].Review || got[0].Harness != "glm" || len(own.Prepared()) != 0 {
				t.Errorf("prepared %+v in the reviewer's, %+v in the implementer's", got, own.Prepared())
			}
			if w := f.rex.Writes(); !strings.Contains(w, " "+reviewer.ReviewDir(CheckoutAt(run.WS))+"\n") {
				t.Errorf("rex writes:\n%s\nwant it started in the reviewer's directory", w)
			}
		})
	}
}

// Every other agent of a run stays in its project's environment.
func TestStageStaysInItsOwnEnvironment(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	own, reviewer := f.apart(t, config.KindPlaypen)
	f.d.Environment = environment.Set{Default: reviewer, ByName: map[string]environment.Environment{"box": own},
		Name: func(string, string) string { return "box" }, Reviews: func(string) string { return "" }}
	ws := filepath.Join(f.root, "o", "r", "issue-11")
	write(t, filepath.Join(ws, "a.txt"), "a\n")
	if _, err := f.d.Stage(t.Context(), StageRun{ID: "r-11", Repo: "o/r", WS: ws, Prompt: "Answer it."}); err != nil {
		t.Fatal(err)
	}
	if len(own.Prepared()) != 1 || len(reviewer.Prepared()) != 0 {
		t.Errorf("prepared %+v in its own, %+v in the reviewer's", own.Prepared(), reviewer.Prepared())
	}
}

// A reviewer holds a place of the environment it works in: none of the implementer's when that is
// another, and one as any agent does when it is the same.
func TestFreshEnvironmentCapOfReviewers(t *testing.T) {
	t.Parallel()
	for kind, full := range map[string]bool{config.KindHost: false, config.KindPlaypen: true} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			f.inEnvironment(t)
			f.names(config.Environment{Kind: kind, Max: 1})
			f.d.Config.Account = minted
			f.members(t)
			f.running(t, "r-1")
			f.set(t, "r-1", func(r *record.Record) { r.Phase, r.Stage = record.PhaseReview, record.StageReview })
			if _, err := f.d.Dispatch(t.Context(), date, ref(t, "o/r#11"), Fresh, ""); errors.Is(err, ErrFull) != full || !full && err != nil {
				t.Errorf("err %v, want it full %v", err, full)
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
	if name, ok := vocab.FullEnvironmentIn(err.Error()); !ok || name != "box" {
		t.Errorf("bosun reads environment %q, %v in: %v", name, ok, err)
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
	if _, err := f.d.admit(context.Background(), "box", read); err == nil || !strings.Contains(err.Error(), "changed meanwhile") {
		t.Errorf("err %v", err)
	}
	release, err := f.d.admit(context.Background(), "box", f.rec(t, "r-11")) // the refusal let go of the lock
	if err != nil {
		t.Fatal(err)
	}
	release()
}

const prepareBox = "run `worklog environment prepare box o/r`"

// isNotReady reports whether err is an environment not prepared for the project.
func isNotReady(err error) bool {
	_, ok := errors.AsType[*environment.NotReadyError](err)
	return ok
}

// A new agent whose environment is not prepared for its project is refused before anything is closed,
// made or claimed, at each stage that starts one there: a fresh dispatch, one again, a response, a
// rework and a run sent back. Its review, in another environment, goes on, and so does all of it once the
// environment is prepared.
func TestNotReadyRefusesBeforeAnythingChanges(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	own, reviewer := f.apart(t, config.KindPlaypen)
	f.d.Environment = environment.Set{Default: reviewer, ByName: map[string]environment.Environment{"box": own},
		Name: func(string, string) string { return "box" }, Reviews: func(string) string { return "" }}
	ctx := t.Context()
	fresh := func() error {
		_, err := f.d.Dispatch(ctx, date, ref(t, "o/r#11"), Fresh, "")
		return err
	}
	ws := filepath.Join(f.root, "o", "r", "issue-11")
	refused := func(what string, start func() error) {
		t.Helper()
		own.NotReady("o/r", "box")
		defer own.NotReady("o/r", "")
		records, writes, prepared := f.records(t), f.rex.Writes(), len(own.Prepared())
		err := start()
		if !isNotReady(err) || !strings.Contains(err.Error(), vocab.EnvironmentNotReady) || !strings.Contains(err.Error(), prepareBox) ||
			strings.Contains(err.Error(), vocab.Refused) || strings.Contains(err.Error(), vocab.EnvironmentFull) {
			t.Errorf("%s: err %v, want it not ready", what, err)
		}
		if f.records(t) != records || f.rex.Writes() != writes || len(own.Prepared()) != prepared || !missing(ws+reworkSuffix) {
			t.Errorf("%s: something changed; rex writes %q", what, strings.TrimPrefix(f.rex.Writes(), writes))
		}
	}

	refused("fresh", fresh)
	if !missing(ws) {
		t.Error("a checkout was made")
	}
	own.NotReady("x/y", "box")
	if err := fresh(); err != nil {
		t.Fatal(err)
	}
	pane := f.rec(t, "r-11").Pane
	f.rex.Edit(func(s *rextest.State) { s.Block(pane).Status = rex.Idle }) // so its tab may close

	stage := StageRun{ID: "r-11", Repo: "o/r", WS: ws, Pane: pane, Prompt: "Answer it."}
	refused("response", func() error { _, err := f.d.Stage(ctx, stage); return err })
	refused("rework", func() error {
		_, err := f.d.Rework(ctx, ReworkRun{Record: f.rec(t, "r-11"), Repo: "o/r", About: about})
		return err
	})
	f.set(t, "r-11", func(r *record.Record) { r.State = note.InReview })
	refused("fresh again", fresh)
	f.set(t, "r-11", func(r *record.Record) {
		r.State, r.Phase, r.Gate = note.Waiting, record.PhaseRefused, publish.GateDeny
		r.Summary = record.RefusedPrefix + " deny: a.txt"
	})
	refused("sent back", func() error { _, err := f.d.SendBack(ctx, date, "r-11"); return err })

	own.NotReady("o/r", "box")
	if _, err := f.d.Review(ctx, ReviewRun{ID: "r-11", Repo: "o/r", WS: ws, Pane: pane, Prompt: "Judge it."}); err != nil {
		t.Errorf("its review: %v", err)
	}
}

// An environment that is full and not prepared for the project says the second, which bosun's reading of
// the first relies on; and one that is prepared no more by the time the agent is says so alike.
func TestNotReadyBeforeFullAndAtPrepare(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	env := f.inEnvironment(t)
	f.names(config.Environment{Kind: config.KindPlaypen, Max: 1})
	f.d.Config.Account = minted
	f.members(t)
	f.running(t, "r-1")
	env.NotReady("o/r", "box")
	if _, err := f.d.Dispatch(t.Context(), date, ref(t, "o/r#11"), Fresh, ""); !isNotReady(err) || errors.Is(err, ErrFull) {
		t.Errorf("full too: %v", err)
	}

	f.names(config.Environment{Kind: config.KindPlaypen})
	env.NotReady("o/r", "")
	env.Fail(&environment.NotReadyError{Environment: "box", Repo: "o/r", Lacks: "no template ready"})
	before := f.records(t)
	if _, err := f.d.Dispatch(t.Context(), date, ref(t, "o/r#11"), Fresh, ""); !isNotReady(err) || f.records(t) != before {
		t.Errorf("at Prepare: %v", err)
	}
}
