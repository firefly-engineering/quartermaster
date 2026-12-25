package refresh

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/firefly-engineering/quartermaster/internal/rex"
	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
	"github.com/firefly-engineering/quartermaster/worklog/internal/publish"
	"github.com/firefly-engineering/quartermaster/worklog/internal/run"
)

// trunkMoves pushes a commit of files onto origin's main, as another PR merging does.
func (e *pubEnv) trunkMoves(files map[string]string) {
	e.t.Helper()
	dir := filepath.Join(e.t.TempDir(), "trunk")
	e.do(e.git, "", "clone", "-q", e.origin, dir)
	for f, body := range files {
		p := filepath.Join(dir, f)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			e.t.Fatal(err)
		}
		e.write(p, body)
		e.do(e.git, dir, "add", f)
	}
	e.do(e.git, dir, "commit", "-q", "-m", "trunk moves")
	e.do(e.git, dir, "push", "-q", "origin", "HEAD:main")
}

// parent is the parent of origin's commit c.
func (e *pubEnv) parent(c string) string {
	return strings.TrimSpace(e.do(e.git, "", "--git-dir", e.origin, "rev-parse", c+"^"))
}

// conflicted reports whether origin's commit c holds a jj conflict.
func (e *pubEnv) conflicted(c string) bool {
	return strings.Contains(e.do(e.git, "", "--git-dir", e.origin, "ls-tree", "-r", "--name-only", c), ".jjconflict")
}

// A stack forked from an older trunk, with trunk moved on by a commit to other files (a workflow
// among them), is judged from its fork point and published whole on origin's current head.
func TestPublishRebasesOntoMovedTrunk(t *testing.T) {
	t.Parallel()
	for _, jjProject := range []bool{true, false} {
		t.Run(map[bool]string{true: "jj", false: "git"}[jjProject], func(t *testing.T) {
			t.Parallel()
			e := newPubEnvOf(t, jjProject)
			if jjProject {
				e.commit("main", "s1", map[string]string{"1.txt": "1\n"})
				e.commit("s1", "s2", map[string]string{"2.txt": "2\n"})
			} else {
				e.gitCommit("main", "s1", map[string]string{"1.txt": "1\n"})
				e.gitCommit("s1", "s2", map[string]string{"2.txt": "2\n"})
			}
			e.trunkMoves(map[string]string{"other.txt": "o\n", ".github/workflows/ci.yml": "on: push\n"})
			head := e.originHas("main")
			e.report(publish.Change{Bookmark: "s1", Title: "one", Body: "1"}, publish.Change{Bookmark: "s2", Title: "two", Body: "2"})
			applied, skipped := e.v.run(e.rec)
			if len(applied) != 1 || applied[0].To != "IN_REVIEW" {
				t.Fatalf("applied %+v\nskipped %+v", applied, skipped)
			}
			s1, s2 := e.originHas("s1"), e.originHas("s2")
			if e.parent(s1) != head || e.parent(s2) != s1 {
				t.Errorf("s1 %s on %s, s2 on %s; trunk is %s", s1, e.parent(s1), e.parent(s2), head)
			}
			if !e.signed(s1) || !e.signed(s2) {
				t.Error("unsigned")
			}
		})
	}
}

// When trunk's new commit conflicts with the run's, the stack is published whole on its old
// base, and nothing conflicted is pushed.
func TestPublishConflictKeepsOldBase(t *testing.T) {
	t.Parallel()
	e := newPubEnv(t)
	old := e.originHas("main")
	e.commit("main", "s1", map[string]string{"1.txt": "1\n"})
	e.commit("s1", "s2", map[string]string{"2.txt": "2\n"})
	e.trunkMoves(map[string]string{"1.txt": "trunk's\n"})
	e.report(publish.Change{Bookmark: "s1", Title: "one", Body: "1"}, publish.Change{Bookmark: "s2", Title: "two", Body: "2"})
	applied, skipped := e.v.run(e.rec)
	if len(applied) != 1 || applied[0].To != "IN_REVIEW" {
		t.Fatalf("applied %+v\nskipped %+v", applied, skipped)
	}
	if r := e.v.get("r-7"); r.State != note.InReview {
		t.Errorf("record %+v", r)
	}
	s1, s2 := e.originHas("s1"), e.originHas("s2")
	if e.parent(s1) != old || e.parent(s2) != s1 {
		t.Errorf("s1 %s on %s, s2 on %s; old base %s", s1, e.parent(s1), e.parent(s2), old)
	}
	for _, c := range []string{s1, s2} {
		if e.conflicted(c) || !e.signed(c) {
			t.Errorf("%s is conflicted or unsigned", c)
		}
	}
}

// A later report of a run whose stack is pushed is never rebased, trunk moved or not: the new
// change goes on top of the pushed branch, on the base it has.
func TestPublishLaterReportIsNotRebased(t *testing.T) {
	t.Parallel()
	e := newPubEnv(t)
	e.commit("main", "s1", map[string]string{"1.txt": "1\n"})
	e.report(publish.Change{Bookmark: "s1", Title: "one", Body: "1"})
	if applied, skipped := e.v.run(e.rec); len(applied) != 1 || applied[0].To != "IN_REVIEW" {
		t.Fatalf("applied %+v\nskipped %+v", applied, skipped)
	}
	s1 := e.originHas("s1")

	e.trunkMoves(map[string]string{"other.txt": "o\n"})
	e.rerun()
	e.commit("s1", "s2", map[string]string{"2.txt": "2\n"})
	e.report(publish.Change{Bookmark: "s1", Title: "one", Body: "1"}, publish.Change{Bookmark: "s2", Title: "two", Body: "2"})
	if applied, skipped := e.v.run(e.rec); len(applied) != 1 || applied[0].To != "IN_REVIEW" {
		t.Fatalf("applied %+v\nskipped %+v", applied, skipped)
	}
	// s1 is unchanged, so origin keeps the commit it has, on the base it had.
	now := e.originHas("s1")
	if now != s1 {
		t.Errorf("s1 is %s, was %s", now, s1)
	}
	if s2 := e.originHas("s2"); e.parent(s2) != now || !e.signed(s2) {
		t.Errorf("s2 %s on %s, want on %s", s2, e.parent(s2), now)
	}
}

// A workflow the worker changed is refused though trunk moved, and one that shares no history
// with trunk is refused at the bookmarks gate.
func TestPublishForkPointRefusals(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		rev, file, why string
	}{
		"deny":    {"main", ".github/workflows/x.yml", "deny: .github/workflows/x.yml"},
		"no fork": {"root()", "a.txt", `bookmarks: "feat" has no fork point with trunk`},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newPubEnv(t)
			e.commit(tc.rev, "feat", map[string]string{tc.file: "x\n"})
			e.trunkMoves(map[string]string{"other.txt": "o\n"})
			e.report(publish.Change{Bookmark: "feat", Title: "t", Body: "b"})
			applied, skipped := e.v.run(e.rec)
			if len(applied) != 1 || applied[0].To != "WAITING" || !strings.Contains(applied[0].Summary, tc.why) {
				t.Fatalf("applied %+v\nskipped %+v", applied, skipped)
			}
			if e.originHas("feat") != "" {
				t.Error("pushed")
			}
		})
	}
}

// With publish.review, the verdict names the worker's commits as reported, before the rebase.
func TestPublishReviewBeforeRebase(t *testing.T) {
	t.Parallel()
	e := newReviewEnv(t, rex.Working)
	e.commit("main", "feat", map[string]string{"a.txt": "a\n"})
	e.trunkMoves(map[string]string{"other.txt": "o\n"})
	head := e.originHas("main")
	e.report(publish.Change{Bookmark: "feat", Title: "feat: a", Body: "Adds a."})
	commit := strings.TrimSpace(e.do(e.jj, "", "-R", e.ws, "log", "--no-graph", "-r", "feat", "-T", "commit_id"))
	if applied, _ := e.v.run(e.rec); len(applied) != 1 || applied[0].Publish != run.PublishReview {
		t.Fatalf("applied %+v", applied)
	}
	e.verdict(`{"verdict":"approve","reason":"ok","commits":["` + commit + `"]}`)
	if applied, skipped := e.v.run(e.rec); len(applied) != 1 || applied[0].To != "IN_REVIEW" {
		t.Fatalf("applied %+v\nskipped %+v", applied, skipped)
	}
	if c := e.originHas("feat"); e.parent(c) != head {
		t.Errorf("feat %s on %s, trunk is %s", c, e.parent(c), head)
	}
}
