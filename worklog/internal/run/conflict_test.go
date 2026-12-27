package run

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/firefly-engineering/quartermaster/internal/rex"
	"github.com/firefly-engineering/quartermaster/worklog/internal/dispatch"
	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
	"github.com/firefly-engineering/quartermaster/worklog/internal/publish"
	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
)

// sendsBack gives e a cap of rounds, and a dispatch that claims the record as
// dispatch.Dispatcher.SendBackConflict does. It returns what was sent back.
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
		a, s := e.v.run(e.rec)
		applied1(t, a, s, PublishSentBack)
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
				p, err := e.rec.open(t.Context(), e.v.get("r-7"))
				if err != nil {
					t.Fatal(err)
				}
				f, err := e.rec.facts(t.Context(), p, []publish.Change{{Bookmark: "s1"}, {Bookmark: "s2"}, {Bookmark: "s3"}})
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
