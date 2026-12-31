package run

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/firefly-engineering/quartermaster/worklog/internal/publish"
	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
	"github.com/firefly-engineering/quartermaster/worklog/internal/runlog"
)

// again has the stopped run of e sent back with comments, as a review does, and answers in the next report.
func (e *pubEnv) again(work func(), comments int, answers ...publish.CommentAnswer) *record.Record {
	e.t.Helper()
	f := e.v.get("r-7").Refusal
	e.rerun()
	if _, err := e.v.store.Update(e.t.Context(), date, "t", "r-7", func(r *record.Record) error {
		r.StartRun()
		r.DevReview = &runlog.DevReview{Base: f.Base, Head: f.Head, Comments: make([]runlog.DevComment, comments)}
		for i := range r.DevReview.Comments {
			r.DevReview.Comments[i].Text = "why?"
		}
		return nil
	}); err != nil {
		e.t.Fatal(err)
	}
	work()
	e.reportOf(publish.Report{State: publish.ReportInReview, Summary: "answered", Answers: answers,
		Changes: []publish.Change{{Bookmark: "feat", Title: "one", Body: "body"}}})
	e.v.run(e.rec)
	r := e.v.get("r-7")
	if !r.ToReview() {
		e.t.Fatalf("phase %q, gate %q (%s)", r.Phase, r.Gate, r.Summary)
	}
	return r
}

// since is the diff of what the next review of r opens on, "" for none.
func (e *pubEnv) since(r *record.Record) string {
	e.t.Helper()
	c, err := e.rec.ReviewCopy(e.t.Context(), r)
	if err != nil || c.SinceErr != nil {
		e.t.Fatal(err, c.SinceErr)
	}
	defer func() {
		if err := c.Close(); err != nil {
			e.t.Error(err)
		}
	}()
	if whole := e.do(e.git, c.Dir, "diff", c.Range); !strings.Contains(whole, "+on: push") {
		e.t.Errorf("the whole change is not there: %q", whole)
	}
	if c.Since == "" {
		return ""
	}
	return e.do(e.git, c.Dir, "log", "-p", "--format=", c.Since)
}

// A run stopped again after a review says so, with what became of the comments, and its next review opens
// on what changed since alone, also when the worker rewrote or rebased its commits.
func TestStoppedAgainAfterAReview(t *testing.T) {
	t.Parallel()
	for name, jjProject := range map[string]bool{"jj": true, "git": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newPubEnvOf(t, jjProject)
			// Each commit is made anew on rev, so the ones before it are on no branch.
			commit := func(rev, a string) {
				files := map[string]string{workflow: "on: push\n", "a.txt": a}
				if jjProject {
					e.commit(rev, "feat", files)
					return
				}
				e.do(e.git, e.ws, "switch", "-q", "-C", "feat", rev)
				if err := os.MkdirAll(filepath.Join(e.ws, filepath.Dir(workflow)), 0o755); err != nil {
					t.Fatal(err)
				}
				e.gitAmend("feat", files, false)
			}
			commit("main", "one\n")
			e.report(publish.Change{Bookmark: "feat", Title: "one", Body: "body"})
			e.v.run(e.rec)
			if r := e.v.get("r-7"); !r.ToReview() || r.Refusal.Reviewed != (runlog.Reviewed{}) {
				t.Fatalf("%q, %+v", r.Summary, r.Refusal)
			}

			r := e.again(func() {}, 2, publish.CommentAnswer{Comment: 2, Answer: "It is needed."})
			const same = "This run was reviewed before, with 2 comments. Nothing changed since, and 1 comment is not answered."
			if r.Refusal.Reviewed != (runlog.Reviewed{Comments: 2, Unanswered: 1}) || !strings.HasPrefix(r.Summary, record.ToReviewPrefix+" deny: ") || !strings.HasSuffix(r.Summary, ". "+same) {
				t.Errorf("%+v, %q", r.Refusal.Reviewed, r.Summary)
			}
			if c := r.DevReview.Comments; c[0].Answer != "" || c[1].Answer != "It is needed." {
				t.Errorf("comments %+v", c)
			}
			if got := e.since(r); got != "" {
				t.Errorf("opens on %q", got)
			}

			r = e.again(func() { commit("main", "two\n") }, 1, publish.CommentAnswer{Comment: 1, Answer: "Done."})
			if !strings.Contains(r.Summary, "Its commits changed since, and the comment is answered.") {
				t.Errorf("%q", r.Summary)
			}
			if got := e.since(r); !strings.Contains(got, "-one\n+two") || strings.Contains(got, "on: push") {
				t.Errorf("opens on %q", got)
			}

			// Trunk moves, and the worker sits on it.
			r = e.again(func() {
				e.trunkMoves(map[string]string{"trunk.txt": "t\n"})
				if jjProject {
					e.do(e.jj, "", "-R", e.ws, "git", "fetch")
					commit("main@origin", "three\n")
				} else {
					e.do(e.git, e.ws, "fetch", "-q", "origin")
					commit("origin/main", "three\n")
				}
			}, 1)
			if r.DevReview.Base == r.Refusal.Base {
				t.Fatal("the run is not rebased")
			}
			if got := e.since(r); !strings.Contains(got, "-two\n+three") || strings.Contains(got, "on: push") || strings.Contains(got, "trunk.txt") {
				t.Errorf("opens on %q", got)
			}

			// What cannot be told apart opens whole.
			r.DevReview.Head = "--output=x"
			c, err := e.rec.ReviewCopy(t.Context(), r)
			if err != nil || c.SinceErr == nil {
				t.Errorf("%v, %v", err, c.SinceErr)
			}
			if err := c.Close(); err != nil {
				t.Error(err)
			}
		})
	}
}
