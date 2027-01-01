package dispatch

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/environment"
	"github.com/firefly-engineering/quartermaster/worklog/internal/environment/environmenttest"
	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
	"github.com/firefly-engineering/quartermaster/worklog/internal/publish"
	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
)

// movedFixture is a fixture whose projects name the environment `to`, of kind, with the playpen `box`
// beside it: each a fake of its own, as the default one, "", is. No harness sets sandbox.
func movedFixture(t *testing.T, kind string) (*fixture, map[string]*environmenttest.Fake) {
	t.Helper()
	f := newFixture(t)
	fakes := map[string]*environmenttest.Fake{"": f.inEnvironment(t), "box": environmenttest.New(t), "to": environmenttest.New(t)}
	f.names(config.Environment{Kind: config.KindPlaypen})
	f.d.Config.Account = minted
	f.d.Config.Environment["to"] = config.Environment{Kind: kind}
	f.d.Config.Projects.Wildcards["o"] = config.Project{Environment: config.EnvironmentNames{"to"}}
	f.d.Environment = environment.Set{Default: fakes[""], ByName: map[string]environment.Environment{"box": fakes["box"], "to": fakes["to"]},
		Name: func(repo, claimed string) string { return f.d.Config.Place(repo, claimed).Name }, Reviews: f.d.Config.ReviewEnvironment}
	return f, fakes
}

// preparedIn says where one agent was prepared, and nowhere else.
func preparedIn(t *testing.T, fakes map[string]*environmenttest.Fake, want string) {
	t.Helper()
	for name, f := range fakes {
		if n := len(f.Prepared()); n != map[bool]int{true: 1}[name == want] {
			t.Errorf("%d prepared in %q, want one in %q alone", n, name, want)
		}
	}
}

// A fresh claim records where its run works, a name or why there is none; a session records nothing.
func TestClaimRecordsItsEnvironment(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		set        func(*fixture)
		mode, want string
	}{
		"playpen": {func(f *fixture) { f.names(config.Environment{Kind: config.KindPlaypen}) }, Fresh, "box"},
		"host":    {func(f *fixture) { f.names(config.Environment{Kind: config.KindHost}) }, Fresh, "box"},
		"sandbox": {func(*fixture) {}, Fresh, environment.BySandbox},
		"none":    {func(f *fixture) { f.d.Config.Harness["glm"] = config.Harness{Kind: "claude"} }, Fresh, environment.None},
		"session": {func(f *fixture) { f.names(config.Environment{Kind: config.KindHost}) }, Session, ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			f.inEnvironment(t)
			f.d.Config.Account = minted
			tc.set(f)
			if _, err := f.d.Dispatch(t.Context(), date, ref(t, "o/r#11"), tc.mode, ""); err != nil {
				t.Fatal(err)
			}
			if r := f.rec(t, "r-11"); r.State != note.InProgress || r.Environment != tc.want {
				t.Errorf("record %s in environment %q, want %q", r.State, r.Environment, tc.want)
			}
		})
	}
}

// A fresh claim of a sandboxed run records whether its project has a review stage. A new dispatch decides
// it anew, and a refused run sent back still owes the review it was claimed with.
func TestClaimRecordsAReviewOwed(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		kind        string
		stage, owed bool // the project's review stage, and what the record held before
		mode        string
		sendBack    bool
		at          record.Stage // where the refused run was
		want        bool
	}{
		"a review stage":                   {kind: config.KindPlaypen, stage: true, mode: Fresh, want: true},
		"none":                             {kind: config.KindPlaypen, mode: Fresh},
		"a session":                        {kind: config.KindPlaypen, stage: true, mode: Session},
		"not sandboxed":                    {kind: config.KindHost, stage: true, mode: Fresh},
		"a new dispatch, the stage gone":   {kind: config.KindPlaypen, owed: true, mode: Fresh},
		"sent back, the stage gone":        {kind: config.KindPlaypen, owed: true, sendBack: true, want: true},
		"sent back from the host":          {kind: config.KindHost, owed: true, sendBack: true, want: true},
		"sent back, the stage added since": {kind: config.KindPlaypen, stage: true, sendBack: true, want: true},
		"sent back, with no stage before":  {kind: config.KindPlaypen, sendBack: true, at: record.StagePublish},
		"sent back from its review":        {kind: config.KindHost, sendBack: true, at: record.StageReview, want: true},
		"sent back from its response":      {kind: config.KindHost, sendBack: true, at: record.StageRespond, want: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f, _ := movedFixture(t, tc.kind)
			project := config.Project{Environment: config.EnvironmentNames{"to"}}
			if tc.stage {
				project.Stages = &config.Stages{Review: &config.ReviewStage{}}
			}
			f.d.Config.Projects.Wildcards["o"] = project
			if tc.owed || tc.sendBack {
				ws := filepath.Join(f.root, "o", "r", "issue-11")
				f.run(t, f.jjBin, "-R", f.jjRepo, "workspace", "add", "--name", "issue-11", mkParent(t, ws))
				f.set(t, "r-11", func(r *record.Record) {
					r.State, r.Phase, r.Gate = note.Waiting, record.PhaseRefused, publish.GateDeny
					r.Summary = record.RefusedPrefix + " deny: x"
					r.WS, r.Harness, r.Environment, r.ReviewOwed, r.Stage = ws, "glm", "box", tc.owed, tc.at
				})
			}
			var err error
			if tc.sendBack {
				_, err = f.d.SendBack(t.Context(), date, "r-11")
			} else {
				_, err = f.d.Dispatch(t.Context(), date, ref(t, "o/r#11"), tc.mode, "")
			}
			if err != nil {
				t.Fatal(err)
			}
			if r := f.rec(t, "r-11"); r.State != note.InProgress || r.ReviewOwed != tc.want {
				t.Errorf("record %s, review owed %v, want %v", r.State, r.ReviewOwed, tc.want)
			}
		})
	}
}

// Every later agent of an open run is prepared where the run was claimed, whatever its project names
// by then, and needs of it: a response, a rework, and a refused run sent back, whose claim keeps the
// value. A review is prepared where that environment's are, and a new dispatch where the project's is.
func TestMovedRunStaysWhereItWasClaimed(t *testing.T) {
	t.Parallel()
	stage := func(f *fixture, r *record.Record) error {
		_, err := f.d.Stage(context.Background(), StageRun{ID: r.ID, Repo: "o/r", WS: r.WS, Environment: r.Environment, Prompt: "Answer it."})
		return err
	}
	review := func(f *fixture, r *record.Record) error {
		_, err := f.d.Review(context.Background(), ReviewRun{ID: r.ID, Repo: "o/r", WS: r.WS, Environment: r.Environment, Prompt: "Judge it."})
		return err
	}
	for name, tc := range map[string]struct {
		claimed  string
		do       func(*fixture, *record.Record) error
		in, kept string // where it is prepared, and what the record holds after
	}{
		"response": {"box", stage, "box", "box"},
		"rework": {"box", func(f *fixture, r *record.Record) error {
			_, err := f.d.Rework(context.Background(), ReworkRun{Record: r, Repo: "o/r", About: about})
			return err
		}, "box", "box"},
		"sent back": {"box", func(f *fixture, r *record.Record) error {
			_, err := f.d.SendBack(context.Background(), date, r.ID)
			return err
		}, "box", "box"},
		"review": {"box", review, "box", "box"},
		"new dispatch": {"box", func(f *fixture, r *record.Record) error {
			_, err := f.d.DispatchItem(context.Background(), date, r.ID, Fresh, "")
			return err
		}, "to", "to"},
		"response, by a sandbox key gone since": {environment.BySandbox, stage, "", environment.BySandbox},
		"review, by a sandbox key gone since":   {environment.BySandbox, review, "", environment.BySandbox},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f, fakes := movedFixture(t, config.KindPlaypen)
			needs := []string{environment.NeedNix} // which the run's environment does not allow
			fakes["box"].SetAllows(environment.Allows{SharedStore: true})
			fakes[""].SetAllows(environment.Allows{SharedStore: true})
			f.d.Config.Projects.Wildcards["o"] = config.Project{Environment: config.EnvironmentNames{"to"}, Needs: needs}
			ws := filepath.Join(f.root, "o", "r", "issue-11")
			f.run(t, f.jjBin, "-R", f.jjRepo, "workspace", "add", "--name", "issue-11", mkParent(t, ws))
			f.set(t, "r-11", func(r *record.Record) {
				r.State, r.Phase, r.Gate = note.Waiting, record.PhaseRefused, publish.GateDeny
				r.Summary = record.RefusedPrefix + " deny: x"
				r.WS, r.Harness, r.Environment = ws, "glm", tc.claimed
				r.SpareWS, r.SpareEnvironment = ws+"-rework", "box"
			})
			if err := tc.do(f, f.rec(t, "r-11")); err != nil {
				t.Fatal(err)
			}
			preparedIn(t, fakes, tc.in)
			r := f.rec(t, "r-11")
			if r.Environment != tc.kept {
				t.Errorf("the record holds %q, want %q", r.Environment, tc.kept)
			}
			if c := PlacedOf(r, r.SpareWS); name != "rework" && c.Claimed != "box" {
				t.Errorf("its spare checkout is in %q", c.Claimed)
			}
		})
	}
}

// The reviewer of a run claimed in a playpen starts there once the run's project is on the host.
func TestReviewOfARunMovedToTheHost(t *testing.T) {
	t.Parallel()
	f, fakes := movedFixture(t, config.KindHost)
	ws := filepath.Join(f.root, "o", "r", "issue-11")
	write(t, filepath.Join(ws, "a.txt"), "a\n")
	pane, err := f.d.Review(t.Context(), ReviewRun{ID: "r-11", Repo: "o/r", WS: ws, Environment: "box", Prompt: "Judge it."})
	if err != nil || pane == "" {
		t.Fatalf("pane %q, %v", pane, err)
	}
	preparedIn(t, fakes, "box")
}

// A run claimed on the host is not sandboxed once its project names a playpen, nor is one claimed in
// none, and one claimed in a playpen stays so on the host.
func TestBoxedByTheRecord(t *testing.T) {
	t.Parallel()
	cfg := config.Config{Environment: map[string]config.Environment{"box": {Kind: config.KindPlaypen}, "open": {Kind: config.KindHost}},
		Projects: config.Projects{Repos: map[string]config.Project{"o/box": {Environment: config.EnvironmentNames{"box"}}, "o/open": {Environment: config.EnvironmentNames{"open"}}}}}
	for _, c := range []struct {
		ws, claimed string
		want        bool
	}{
		{"/ws/o/box/issue-1", "open", false}, {"/ws/o/box/issue-1", environment.None, false}, {"/ws/o/box/issue-1", "", true},
		{"/ws/o/open/issue-1", "box", true}, {"/ws/o/open/issue-1", environment.BySandbox, true}, {"/ws/o/open/issue-1", "", false},
		{"", "box", false}, // a session's
	} {
		if got := Boxed(cfg, &record.Record{AgentRun: record.AgentRun{WS: c.ws, Environment: c.claimed}}); got != c.want {
			t.Errorf("%q claimed in %q: boxed %v", c.ws, c.claimed, got)
		}
	}
}

// A checkout is away by its machine, whichever of its record's two it is and whether or not the other is
// left; only a run's own is one to publish.
func TestAwayByTheCheckout(t *testing.T) {
	t.Parallel()
	const own, spare = "/ws/o/r/issue-1+rework", "/ws/o/r/issue-1"
	cfg := config.Config{Machine: map[string]config.Machine{"shirka": {Rex: "shirka"}, "here": {}}}
	for _, c := range []struct {
		ws, spare, machine, ask string
		away, published         bool
	}{
		{own, spare, "shirka", own, true, true}, {own, spare, "shirka", spare, true, true},
		{"", spare, "shirka", spare, true, false}, {"", spare, "unknown", spare, true, false},
		{"", spare, "here", spare, false, false}, {"", spare, "", spare, false, false}, {"", "", "shirka", "", false, false},
	} {
		r := &record.Record{AgentRun: record.AgentRun{WS: c.ws, SpareWS: c.spare, Machine: c.machine, Environment: environment.None}}
		if away, published := Away(cfg, r, c.ask), Published(cfg, r); away != c.away || published != c.published {
			t.Errorf("%+v: away %v, published %v", c, away, published)
		}
	}
}

// An open run holds a place of the environment it was claimed in, and none of the one its project
// names since.
func TestCapCountsTheRecordedEnvironment(t *testing.T) {
	t.Parallel()
	for now, full := range map[string]bool{"box": true, "to": false} {
		t.Run(now, func(t *testing.T) {
			t.Parallel()
			f, _ := movedFixture(t, config.KindPlaypen)
			for _, name := range []string{"box", "to"} {
				f.d.Config.Environment[name] = config.Environment{Kind: config.KindPlaypen, Max: 1}
			}
			f.d.Config.Projects.Wildcards["o"] = config.Project{Environment: config.EnvironmentNames{now}}
			f.members(t)
			f.running(t, "r-1")
			f.set(t, "r-1", func(r *record.Record) { r.Environment = "box" })
			if _, err := f.d.Dispatch(t.Context(), date, ref(t, "o/r#11"), Fresh, ""); errors.Is(err, ErrFull) != full || !full && err != nil {
				t.Errorf("err %v, want it full %v", err, full)
			}
		})
	}
}

// A recorded environment the configuration no longer has gets no other in its place.
func TestGoneEnvironmentIsRefused(t *testing.T) {
	t.Parallel()
	f, fakes := movedFixture(t, config.KindPlaypen)
	ws := filepath.Join(f.root, "o", "r", "issue-11")
	write(t, filepath.Join(ws, "a.txt"), "a\n")
	_, stage := f.d.Stage(t.Context(), StageRun{ID: "r-11", Repo: "o/r", WS: ws, Environment: "gone", Prompt: "Answer it."})
	_, review := f.d.Review(t.Context(), ReviewRun{ID: "r-11", Repo: "o/r", WS: ws, Environment: "gone", Prompt: "Judge it."})
	for what, err := range map[string]error{"response": stage, "review": review} {
		if !errors.Is(err, environment.ErrNone) || !strings.Contains(err.Error(), "r-11") || !strings.Contains(err.Error(), "gone") {
			t.Errorf("%s: %v", what, err)
		}
	}
	for name, fake := range fakes {
		if len(fake.Prepared()) != 0 {
			t.Errorf("prepared in %q", name)
		}
	}
	if f.started() {
		t.Errorf("rex writes %q", f.rex.Writes())
	}
}

// mkParent makes path's parent, and returns path.
func mkParent(t *testing.T, path string) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}
