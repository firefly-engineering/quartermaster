package run

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/firefly-engineering/quartermaster/internal/rex"
	"github.com/firefly-engineering/quartermaster/internal/rex/rextest"
	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/dispatch"
	"github.com/firefly-engineering/quartermaster/worklog/internal/environment"
	"github.com/firefly-engineering/quartermaster/worklog/internal/environment/environmenttest"
	"github.com/firefly-engineering/quartermaster/worklog/internal/hosttools"
	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
	"github.com/firefly-engineering/quartermaster/worklog/internal/publish"
	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
)

// sendsBack gives e a cap of rounds, and a dispatch that claims the record as
// dispatch.Dispatcher.SendBackConflict does. It returns what was sent back. TestConflictDispatched has
// the real one.
func (e *pubEnv) sendsBack(rounds int) *[]dispatch.ConflictRun {
	e.pol.ConflictRounds = &rounds
	sent := &[]dispatch.ConflictRun{}
	e.rec.SendBack = func(ctx context.Context, date string, c dispatch.ConflictRun) (dispatch.Result, error) {
		_, err := e.v.store.Mutate(ctx, date, "t", func(tx *record.Tx) (string, error) {
			r, err := tx.Get(c.ID)
			if err != nil {
				return "", err
			}
			round := r.ConflictRound + 1
			if err := c.Refresh(r); err != nil {
				return "", err
			}
			if err := r.Move(note.Waiting, c.Summary, date); err != nil {
				return "", err
			}
			if err := r.Claim(c.Summary, date); err != nil {
				return "", err
			}
			r.StartRun()
			r.ConflictRound = round
			return "t", tx.Update(r)
		})
		if err != nil {
			return dispatch.Result{}, err
		}
		*sent = append(*sent, c)
		return dispatch.Result{}, os.Remove(filepath.Join(e.ws, publish.ReportFile))
	}
	return sent
}

// stacked has the worker write s1, 1.txt as body, and s2 above it on the revision on, and report them.
func (e *pubEnv) stacked(on, body string) {
	e.t.Helper()
	e.commit(on, "s1", map[string]string{"1.txt": body})
	e.commit("s1", "s2", map[string]string{"2.txt": "2\n"})
	e.report(publish.Change{Bookmark: "s1", Title: "one", Body: "1"}, publish.Change{Bookmark: "s2", Title: "two", Body: "2"})
}

// commitOf is the id of the worker's bookmark.
func (e *pubEnv) commitOf(bookmark string) string {
	e.t.Helper()
	return strings.TrimSpace(e.do(e.jj, "", "-R", e.ws, "log", "--no-graph", "-r", bookmark, "-T", "commit_id"))
}

// probes is what looking for conflicts left in the project.
func (e *pubEnv) probes() string {
	return e.do(e.jj, "", "-R", e.project, "--ignore-working-copy", "log", "--no-graph", "-r", `description(glob:"`+probeMark+`*")`, "-T", "commit_id")
}

func (e *pubEnv) nothingPublished() {
	e.t.Helper()
	if e.originHas("s1") != "" || e.originHas("s2") != "" || len(e.gh.prs) != 0 {
		e.t.Fatalf("published: s1 %q, s2 %q, PRs %+v", e.originHas("s1"), e.originHas("s2"), e.gh.prs)
	}
}

// A run that conflicts with trunk goes back to its worker with trunk's head and what conflicts, and
// nothing is pushed; trunk moving on meanwhile sends it back again, which counts; and once its line
// sits on trunk its PRs open there, though its report is the same as before.
func TestConflictSendsBack(t *testing.T) {
	t.Parallel()
	e := newPubEnv(t)
	sent := e.sendsBack(2)
	e.stacked("main", "1\n")
	for round, body := range []string{"trunk's\n", "trunk's again\n"} {
		e.trunkMoves(map[string]string{"1.txt": body})
		s1 := e.commitOf("s1")
		res := e.v.settle(e.rec)
		a := res.applied
		applied1(t, a, res.skipped, PublishSentBack)
		if !slices.Equal(res.started, []string{"r-7"}) {
			t.Errorf("started %q", res.started)
		}
		e.nothingPublished()
		if len(*sent) != round+1 {
			t.Fatalf("sent back %d times, want %d", len(*sent), round+1)
		}
		got, want := (*sent)[round], []publish.Conflict{{Commit: s1, Files: []string{"1.txt"}}}
		if got.Trunk != "main" || got.Head != e.originHas("main") || !reflect.DeepEqual(got.Conflicts, want) {
			t.Errorf("sent %+v, want head %s and %+v", got, e.originHas("main"), want)
		}
		r := e.v.get("r-7")
		if r.State != note.InProgress || r.Phase != record.PhaseWorking || r.WaitingSince != "" || r.ConflictRound != round+1 ||
			!strings.Contains(r.Summary, "conflicts with main in 1 file") || a[0].To != "IN_PROGRESS" || a[0].Summary != r.Summary {
			t.Errorf("record %+v\napplied %+v", r, a[0])
		}
		if left := e.probes(); left != "" {
			t.Errorf("copies left in the project: %s", left)
		}
		e.do(e.jj, "", "-R", e.ws, "git", "fetch")
		e.stacked("main@origin", "both\n")
	}
	head := e.originHas("main")
	a, s := e.v.run(e.rec)
	applied1(t, a, s, PublishDone)
	s1, s2 := e.originHas("s1"), e.originHas("s2")
	if len(e.gh.prs) != 2 || e.parent(s1) != head || e.parent(s2) != s1 || e.conflicted(s1) || e.conflicted(s2) {
		t.Errorf("PRs %+v; s1 %s on %s, s2 %s on %s, trunk %s", e.gh.prs, s1, e.parent(s1), s2, e.parent(s2), head)
	}
}

// At the cap the run is published on its fork point, and its PR conflicts with its base: what
// GitHub calls not mergeable, which bosun's unblock pass acts on.
func TestConflictAtTheCap(t *testing.T) {
	t.Parallel()
	e := newPubEnv(t)
	sent := e.sendsBack(1)
	fork := e.originHas("main")
	e.stacked("main", "1\n")
	e.trunkMoves(map[string]string{"1.txt": "trunk's\n"})
	a, s := e.v.run(e.rec)
	applied1(t, a, s, PublishSentBack)
	e.stacked("main", "1 still\n") // its worker did not rebase
	a, s = e.v.run(e.rec)
	applied1(t, a, s, PublishDone)
	s1 := e.originHas("s1")
	if len(*sent) != 1 || e.parent(s1) != fork || e.conflicted(s1) {
		t.Errorf("sent back %d times; s1 %s on %s, fork point %s", len(*sent), s1, e.parent(s1), fork)
	}
	if r := e.v.get("r-7"); r.State != note.InReview || r.PR != prURL(1) {
		t.Errorf("record %+v", r)
	}
	cmd := exec.Command(e.git, "--git-dir", e.origin, "merge-tree", "--write-tree", "main", "s1")
	cmd.Env = e.env
	var exit *exec.ExitError
	if out, err := cmd.CombinedOutput(); !errors.As(err, &exit) || exit.ExitCode() != 1 {
		t.Errorf("s1 merges into main: %v\n%s", err, out)
	}
}

// Each file is named at the lowest commit it conflicts in, whatever its name, in a jj project and a
// git one; a line that moves cleanly has none, and nothing of the project changes for it.
func TestConflictsNamesFiles(t *testing.T) {
	t.Parallel()
	for name, jjProject := range map[string]bool{"jj": true, "git": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newPubEnvOf(t, jjProject)
			commit := e.commit
			if !jjProject {
				commit = e.gitCommit
			}
			odd := "an odd\nname"
			commit("main", "s1", map[string]string{"1.txt": "1\n"})
			commit("s1", "s2", map[string]string{"2.txt": "2\n"})
			commit("s2", "s3", map[string]string{"1.txt": "1 again\n", odd: "3\n"})
			look := func() []publish.Conflict {
				p, err := e.rec.as("o/r").open(t.Context(), e.v.get("r-7"))
				if err != nil {
					t.Fatal(err)
				}
				f, err := e.rec.as("o/r").facts(t.Context(), p, []publish.Change{{Bookmark: "s1"}, {Bookmark: "s2"}, {Bookmark: "s3"}})
				if err != nil {
					t.Fatal(err)
				}
				got, err := e.rec.conflicts(p, f.Fork, f.Top())
				if err != nil {
					t.Fatal(err)
				}
				after, err := headsOf(p.jj, false)
				if err != nil || !reflect.DeepEqual(after, p.local) {
					t.Errorf("bookmarks %v, %v, were %v", after, err, p.local)
				}
				if left, err := holds(p.jj, `description(glob:"`+probeMark+`*")`); err != nil || left {
					t.Errorf("copies left: %v, %v", left, err)
				}
				return got
			}
			e.trunkMoves(map[string]string{"other.txt": "o\n"})
			if got := look(); got != nil {
				t.Errorf("a clean line conflicts: %+v", got)
			}
			e.trunkMoves(map[string]string{"1.txt": "trunk's\n", odd: "trunk's\n"})
			id := func(b string) string { return strings.TrimSpace(e.do(e.git, e.ws, "rev-parse", b)) }
			want := []publish.Conflict{{Commit: id("s1"), Files: []string{"1.txt"}}, {Commit: id("s3"), Files: []string{odd}}}
			if got := look(); !reflect.DeepEqual(got, want) {
				t.Errorf("got %+v, want %+v", got, want)
			}
		})
	}
}

// With a review stage the conflict is looked for before the reviewer starts, and again once it has
// read the changes, trunk having moved: only then was a reviewer started. A clean look changes no
// commit the reviewer names.
func TestConflictBeforeReview(t *testing.T) {
	t.Parallel()
	e := newReviewEnv(t, rex.Working)
	sent := e.sendsBack(2)
	e.commit("main", "feat", map[string]string{"a.txt": "a\n"})
	change := publish.Change{Bookmark: "feat", Title: "feat: a", Body: "Adds a."}
	e.report(change)
	e.trunkMoves(map[string]string{"a.txt": "trunk's\n"})
	a, s := e.v.run(e.rec)
	applied1(t, a, s, PublishSentBack)
	if e.dispatched() != 0 || len(*sent) != 1 {
		t.Fatalf("%d reviewers, sent back %d times", e.dispatched(), len(*sent))
	}

	e.do(e.jj, "", "-R", e.ws, "git", "fetch")
	e.commit("main@origin", "feat", map[string]string{"a.txt": "both\n"})
	e.report(change)
	e.trunkMoves(map[string]string{"other.txt": "o\n"})
	a, s = e.v.run(e.rec)
	applied1(t, a, s, PublishReview)
	e.trunkMoves(map[string]string{"a.txt": "trunk's again\n"})
	if a, _ := e.v.run(e.rec); len(a) != 0 || len(*sent) != 1 {
		t.Fatalf("applied %+v while the reviewer has written nothing", a)
	}
	e.reviewerWrites(recommendations(t, []string{e.head("feat")}, advice))
	a, s = e.v.run(e.rec)
	applied1(t, a, s, PublishSentBack)
	r := e.v.get("r-7")
	if e.dispatched() != 1 || r.ConflictRound != 2 || r.ReviewRound != 0 || len(r.Earlier) != 1 || e.originHas("feat") != "" {
		t.Errorf("%d reviewers, record %+v", e.dispatched(), r)
	}
}

// A run refused at another gate and tried again goes back too, once that gate passes: no PR opens
// conflicted for it.
func TestConflictOfARefusedRun(t *testing.T) {
	t.Parallel()
	e := newPubEnv(t)
	sent := e.sendsBack(2)
	e.pol.MaxFiles = 1
	e.stacked("main", "1\n")
	e.trunkMoves(map[string]string{"1.txt": "trunk's\n"})
	a, s := e.v.run(e.rec)
	applied1(t, a, s, PublishRefused)
	e.pol.MaxFiles = 0
	a, err := e.v.publish(e.rec, false)
	if err != nil || len(a) != 1 || a[0].Publish != PublishSentBack || a[0].From != "WAITING" || a[0].To != "IN_PROGRESS" {
		t.Fatalf("applied %+v, %v", a, err)
	}
	if r := e.v.get("r-7"); r.State != note.InProgress || r.Phase != record.PhaseWorking || r.ConflictRound != 1 || r.Gate != "" || len(*sent) != 1 {
		t.Errorf("record %+v", r)
	}
	e.nothingPublished()
}

// A send-back that cannot be made leaves the run awaiting, with its report, for the next refresh;
// one whose record changed meanwhile writes nothing.
func TestConflictNotSentBack(t *testing.T) {
	t.Parallel()
	e := newPubEnv(t)
	sent := e.sendsBack(2)
	works := e.rec.SendBack
	e.stacked("main", "1\n")
	e.trunkMoves(map[string]string{"1.txt": "trunk's\n"})

	e.rec.SendBack = func(ctx context.Context, date string, c dispatch.ConflictRun) (dispatch.Result, error) {
		if _, err := e.v.store.Update(ctx, date, "t", c.ID, func(r *record.Record) error { r.Pane = "w9/p9"; return nil }); err != nil {
			t.Error(err)
		}
		return works(ctx, date, c)
	}
	a, s := e.v.run(e.rec)
	if len(a) != 0 || len(s) != 1 || !strings.Contains(s[0].Reason, "its marker changed") || len(*sent) != 0 {
		t.Fatalf("applied %+v\nskipped %+v", a, s)
	}

	e.rec.SendBack = func(context.Context, string, dispatch.ConflictRun) (dispatch.Result, error) {
		return dispatch.Result{}, errors.New("rex is down")
	}
	a, s = e.v.run(e.rec)
	applied1(t, a, s, PublishAwaiting)
	if r := e.v.get("r-7"); r.State != note.InProgress || r.Phase != record.PhaseAwaiting || r.ConflictRound != 0 {
		t.Errorf("record %+v", r)
	}
	e.nothingPublished()
	e.rec.SendBack = works
	a, s = e.v.run(e.rec)
	applied1(t, a, s, PublishSentBack)
	if len(*sent) != 1 {
		t.Errorf("sent back %d times", len(*sent))
	}
}

// dispatches gives e a cap of two rounds and the real dispatcher, over e's rex, vault and checkouts. The
// environment its agents start in is a fake, which it returns.
func (e *reviewEnv) dispatches() *environmenttest.Fake {
	e.t.Helper()
	rounds := 2
	e.pol.ConflictRounds = &rounds
	e.rx.Edit(func(s *rextest.State) { s.Workspace("w1", "r") })
	env := environmenttest.New(e.t)
	e.rec.SendBack = dispatch.Dispatcher{
		Config: config.Config{
			Dispatch:    config.Dispatch{WorkspaceRoot: e.root},
			Harness:     map[string]config.Harness{"box": {Kind: "claude", Sandbox: config.SandboxPlaypen}},
			Models:      []config.Model{{Name: "m", Channels: []config.Channel{{Harness: "box"}}}},
			TierMinimum: map[string]string{config.DefaultTier: "m"},
			Projects: config.Projects{Repos: map[string]config.Project{
				"o/r": {Path: e.project, Stages: &config.Stages{Review: &e.stage}},
			}},
		},
		Engine:      e.v.store.Engine,
		Host:        hosttools.Tools{Rex: e.rx.Client(), JJ: hosttools.Program(e.jj, e.env), Git: hosttools.Program(e.git, e.env), Env: e.env},
		Environment: environment.Set{Default: env},
		TempDir:     e.t.TempDir(),
	}.SendBackConflict
	return env
}

// The publisher and the real dispatcher together, whatever the run was at: what the run proved and the
// new claim are on the record in one write, the report is gone, and the line the worker then reports is
// taken as the new run's.
func TestConflictDispatched(t *testing.T) {
	t.Parallel()
	change := publish.Change{Bookmark: "feat", Title: "feat: a", Body: "Adds a."}
	for name, c := range map[string]struct {
		before  func(e *reviewEnv) // brings the run to where its next look finds the conflict
		retry   bool               // that look is one the developer asks for
		earlier int                // the recommendations kept of the loop of review before
	}{
		"its first report": {before: func(*reviewEnv) {}},
		"after a review": {earlier: 1, before: func(e *reviewEnv) {
			e.reviewing()
			e.reviewerWrites(recommendations(e.t, []string{e.head("feat")}, advice))
		}},
		"refused before": {retry: true, before: func(e *reviewEnv) {
			e.pol.MaxFiles = 1
			e.commit("feat", "feat", map[string]string{"b.txt": "b\n"})
			e.report(change)
			a, s := e.v.run(e.rec)
			applied1(e.t, a, s, PublishRefused)
			e.pol.MaxFiles = 0
		}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newReviewEnv(t, rex.Idle)
			env := e.dispatches()
			e.changed()
			c.before(e)
			e.trunkMoves(map[string]string{"a.txt": "trunk's\n"})
			var a []Applied
			var s []Skipped
			if c.retry {
				var err error
				if a, err = e.v.publish(e.rec, false); err != nil {
					t.Fatal(err)
				}
			} else {
				a, s = e.v.run(e.rec)
			}
			applied1(t, a, s, PublishSentBack)
			r := e.v.get("r-7")
			if r.State != note.InProgress || r.Phase != record.PhaseWorking || r.ConflictRound != 1 || r.Report != "" || r.Gate != "" || r.Refusal != nil ||
				r.WaitingSince != "" || r.ReviewRound != 0 || len(r.Recommendations) != 0 || len(r.Earlier) != c.earlier || !r.ReviewOwed || r.Summary != a[0].Summary {
				t.Errorf("record %+v", r)
			}
			if r.Pane == "" || r.Pane == reviewerPane || len(env.Prepared()) != 1 || !strings.Contains(e.rx.Writes(), e.originHas("main")) {
				t.Errorf("pane %s, prepared %+v, rex:\n%s", r.Pane, env.Prepared(), e.rx.Writes())
			}
			if _, err := os.Lstat(filepath.Join(e.ws, publish.ReportFile)); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("the report is still there: %v", err)
			}

			e.do(e.jj, "", "-R", e.ws, "git", "fetch")
			e.commit("main@origin", "feat", map[string]string{"a.txt": "both\n"})
			e.report(change)
			reviewers := e.dispatched()
			a, s = e.v.run(e.rec)
			applied1(t, a, s, PublishReview)
			if r := e.v.get("r-7"); e.dispatched() != reviewers+1 || r.ConflictRound != 1 || r.ReviewRound != 1 {
				t.Errorf("%d reviewers, record %+v", e.dispatched(), r)
			}
		})
	}
}

// A send-back that cannot be made is warned of once, with the way out, whatever keeps it from being made.
// The result has the environment that one waits for, for bosun's event.
func TestConflictNotDispatchedWarnsOnce(t *testing.T) {
	t.Parallel()
	for name, fail := range map[string]func(*environmenttest.Fake){
		"not ready":    func(env *environmenttest.Fake) { env.NotReady("o/r", "box") },
		"not prepared": func(env *environmenttest.Fake) { env.Fail(errors.New("no room")) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newReviewEnv(t, rex.Idle)
			fail(e.dispatches())
			e.changed()
			e.trunkMoves(map[string]string{"a.txt": "trunk's\n"})
			for range 2 { // as its report is applied, and from the record
				s := e.v.settle(e.rec)
				if len(s.warnings) != 1 || !strings.Contains(s.warnings[0], "worklog publish --force r-7") {
					t.Errorf("warnings %q", s.warnings)
				}
				if ready := name != "not ready"; ready != (len(s.waits) == 0) || !ready && (s.waits[0].Environment != "box" || s.waits[0].Repo != "o/r") {
					t.Errorf("waits %+v", s.waits)
				}
			}
			if r := e.v.get("r-7"); r.State != note.InProgress || r.Phase != record.PhaseAwaiting || r.ConflictRound != 0 || e.dispatched() != 0 {
				t.Errorf("record %+v", r)
			}
			if a, err := e.v.publish(e.rec, true); err != nil || len(a) != 1 || a[0].Publish != PublishDone {
				t.Errorf("forced: %+v, %v", a, err)
			}
		})
	}
}
