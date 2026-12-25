package refresh

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
	"github.com/firefly-engineering/quartermaster/worklog/internal/publish"
	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
)

// gitCommit has a git project's worker commit files on branch name, made at rev, in its clone.
func (e *pubEnv) gitCommit(rev, name string, files map[string]string) {
	e.t.Helper()
	e.do(e.git, e.ws, "switch", "-q", "-C", name, rev)
	e.gitAmend(name, files, false)
}

// gitAmend commits files on branch name, a new commit, or the branch's own amended.
func (e *pubEnv) gitAmend(name string, files map[string]string, amend bool) {
	e.t.Helper()
	e.do(e.git, e.ws, "switch", "-q", name)
	for f, body := range files {
		e.write(filepath.Join(e.ws, f), body)
		e.do(e.git, e.ws, "add", f)
	}
	args := []string{"commit", "-q", "-m", name}
	if amend {
		args = append(args, "--amend")
	}
	e.do(e.git, e.ws, args...)
}

// checkoutState is what the developer's git checkout must keep: its HEAD, branch, status and
// branches but the run's, and no .jj.
func (e *pubEnv) checkoutState() string {
	e.t.Helper()
	if _, err := os.Lstat(filepath.Join(e.project, ".jj")); err == nil {
		e.t.Error("the git checkout has a .jj")
	}
	var b strings.Builder
	for _, args := range [][]string{
		{"rev-parse", "HEAD"}, {"symbolic-ref", "HEAD"}, {"status", "--porcelain", "--untracked-files=all"},
		{"for-each-ref", "--format=%(refname) %(objectname)", "refs/heads/", "--exclude=refs/heads/qm/"},
	} {
		b.WriteString(e.do(e.git, e.project, args...))
	}
	return b.String()
}

// unblock has the record run again, as review comments do, and drops the applied report.
func (e *pubEnv) unblock() {
	e.t.Helper()
	if _, err := e.v.store.Mutate(e.t.Context(), date, "t", func(tx *record.Tx) (string, error) {
		r, err := tx.Get("r-7")
		if err != nil {
			return "", err
		}
		if err := r.Claim("review comments", date); err != nil {
			return "", err
		}
		return "t", tx.Update(r)
	}); err != nil {
		e.t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(e.ws, publish.ReportFile)); err != nil {
		e.t.Fatal(err)
	}
}

// A git project's run is published through the publisher's own jj repository over the
// checkout's store: a stack of two is pushed signed with its PRs, then a second report updates
// the top branch. The checkout keeps its HEAD, branches and an uncommitted file, and gets no
// .jj; the publisher's repository is made once, holds no files, and is reused.
func TestPublishGitProject(t *testing.T) {
	t.Parallel()
	e := newPubEnvOf(t, false)
	e.write(filepath.Join(e.project, "wip.txt"), "uncommitted\n")
	before := e.checkoutState()

	e.gitCommit("main", "s1", map[string]string{"1.txt": "1\n"})
	e.gitCommit("s1", "s2", map[string]string{"2.txt": "2\n"})
	e.report(publish.Change{Bookmark: "s1", Title: "one", Body: "1"}, publish.Change{Bookmark: "s2", Title: "two", Body: "2"})
	applied, skipped := e.v.run(e.rec)
	if len(applied) != 1 || applied[0].To != "IN_REVIEW" || applied[0].PR != prURL(1) {
		t.Fatalf("applied %+v\nskipped %+v", applied, skipped)
	}
	if r := e.v.get("r-7"); r.State != note.InReview || !slices.Equal(r.Branches, []string{"s1", "s2"}) {
		t.Errorf("record %+v", r)
	}
	if len(e.gh.prs) != 2 || e.gh.prs[0].base != "main" || e.gh.prs[1].base != "s1" {
		t.Fatalf("PRs %+v", e.gh.prs)
	}
	if !slices.EqualFunc(e.gh.stacks, [][]int{{1, 2}}, slices.Equal) {
		t.Errorf("stacks %v", e.gh.stacks)
	}
	oldS1, oldS2 := e.originHas("s1"), e.originHas("s2")
	for _, b := range []string{"s1", "s2"} {
		if c := e.originHas(b); c == "" || !e.signed(c) {
			t.Errorf("origin's %s %q is missing or unsigned", b, c)
		}
	}
	if got := e.checkoutState(); got != before {
		t.Errorf("the checkout changed:\n%s\nwas:\n%s", got, before)
	}
	pub := filepath.Join(e.rec.Run.PublisherDir, "o", "r")
	if names := entries(t, pub); !slices.Equal(names, []string{".jj"}) {
		t.Errorf("the publisher's repository holds %v", names)
	}
	sentinel := filepath.Join(pub, ".jj", "kept")
	e.write(sentinel, "")

	// The worker reworks s2 and reports again.
	e.unblock()
	e.gitAmend("s2", map[string]string{"2.txt": "2 reworked\n"}, true)
	e.report(publish.Change{Bookmark: "s1", Title: "one", Body: "1"}, publish.Change{Bookmark: "s2", Title: "two, reworked", Body: "2"})
	applied, skipped = e.v.run(e.rec)
	if len(applied) != 1 || applied[0].To != "IN_REVIEW" {
		t.Fatalf("applied %+v\nskipped %+v", applied, skipped)
	}
	if len(e.gh.prs) != 2 || e.gh.prs[1].title != "two, reworked" {
		t.Errorf("PRs %+v", e.gh.prs)
	}
	if got := e.originHas("s1"); got != oldS1 {
		t.Errorf("origin's unchanged s1 moved from %s to %s", oldS1, got)
	}
	nowS2 := e.originHas("s2")
	if nowS2 == oldS2 || !e.signed(nowS2) {
		t.Errorf("origin's s2 %s, was %s", nowS2, oldS2)
	}
	if parent := e.originParent(nowS2); parent != oldS1 {
		t.Errorf("reworked s2's parent is %s, want unchanged s1 %s", parent, oldS1)
	}
	if got := e.do(e.git, "", "--git-dir", e.origin, "show", e.originHas("s2")+":2.txt"); got != "2 reworked\n" {
		t.Errorf("origin's s2 has 2.txt %q", got)
	}
	if _, err := os.Stat(sentinel); err != nil {
		t.Errorf("the publisher's repository was made again: %v", err)
	}
	if got := e.checkoutState(); got != before {
		t.Errorf("the checkout changed:\n%s\nwas:\n%s", got, before)
	}
}

// A git project's run of one change is pushed signed, its PR opened, and the record moves to
// IN_REVIEW.
func TestPublishGitProjectOneChange(t *testing.T) {
	t.Parallel()
	e := newPubEnvOf(t, false)
	e.gitCommit("main", "feat", map[string]string{"a.txt": "a\n"})
	e.report(publish.Change{Bookmark: "feat", Title: "a", Body: "b"})
	applied, skipped := e.v.run(e.rec)
	if len(applied) != 1 || applied[0].To != "IN_REVIEW" || applied[0].PR != prURL(1) {
		t.Fatalf("applied %+v\nskipped %+v", applied, skipped)
	}
	if r := e.v.get("r-7"); r.State != note.InReview || r.PR != prURL(1) || !slices.Equal(r.Branches, []string{"feat"}) {
		t.Errorf("record %+v", r)
	}
	if c := e.originHas("feat"); c == "" || !e.signed(c) {
		t.Errorf("origin's feat %q is missing or unsigned", c)
	}
	if len(e.gh.prs) != 1 || e.gh.prs[0].head != "feat" || e.gh.prs[0].base != "main" || len(e.gh.stacks) != 0 {
		t.Errorf("PRs %+v, stacks %v", e.gh.prs, e.gh.stacks)
	}
}

// A project whose checkout is neither jj's nor git's is refused, naming it.
func TestPublishNeitherJJNorGit(t *testing.T) {
	t.Parallel()
	e := newPubEnvOf(t, false)
	e.gitCommit("main", "feat", map[string]string{"a.txt": "a\n"})
	e.report(publish.Change{Bookmark: "feat", Title: "a", Body: "b"})
	plain := t.TempDir()
	e.rec.Projects.Repos["o/r"] = config.Project{Path: plain}
	applied, skipped := e.v.run(e.rec)
	if len(applied) != 1 || applied[0].To != "WAITING" ||
		applied[0].Summary != "publish refused: project: o/r: "+plain+" is neither a jj nor a git checkout" {
		t.Fatalf("applied %+v\nskipped %+v", applied, skipped)
	}
	if e.originHas("feat") != "" || len(e.gh.prs) != 0 {
		t.Error("published")
	}
}

func entries(t *testing.T, dir string) []string {
	t.Helper()
	des, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, d := range des {
		names = append(names, d.Name())
	}
	return names
}
