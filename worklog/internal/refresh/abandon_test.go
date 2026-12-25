package refresh

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/firefly-engineering/quartermaster/worklog/internal/publish"
)

// offTrunk is the visible commits of repo, a jj repository, that are neither on trunk, as
// origin has it, nor a workspace's working copy, and any divergent one.
func (e *pubEnv) offTrunk(repo string) string {
	e.t.Helper()
	return e.do(e.jj, "", "-R", repo, "--ignore-working-copy", "log", "--no-graph",
		"-r", "all() ~ ::(present(main@origin) | working_copies())", "-T", `description.first_line() ++ "\n"`) +
		e.do(e.jj, "", "-R", repo, "--ignore-working-copy", "log", "--no-graph",
			"-r", "all()", "-T", `if(divergent, "divergent " ++ description.first_line() ++ "\n")`)
}

// close removes the run's checkout, as refresh does for a closed record, and returns the
// repository its commits were visible in besides the project: "" for a jj project.
func (e *pubEnv) close(jjProject bool) string {
	e.t.Helper()
	g := &gatherer{Reconciler: e.rec}
	if reason := g.removeCheckout(e.t.Context(), e.ws); reason != "" {
		e.t.Fatalf("kept: %s", reason)
	}
	if jjProject {
		return ""
	}
	return filepath.Join(e.rec.Run.PublisherDir, "o", "r")
}

// Closing a published and merged run leaves none of its commits visible off trunk; until then,
// what was published stays.
func TestClosePublishedRunLeavesNoCommit(t *testing.T) {
	t.Parallel()
	for _, jjProject := range []bool{true, false} {
		name := map[bool]string{true: "jj", false: "git"}[jjProject]
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newPubEnvOf(t, jjProject)
			commit := e.commit
			if !jjProject {
				commit = e.gitCommit
			}
			commit("main", "feat", map[string]string{"a.txt": "a\n"})
			e.report(publish.Change{Bookmark: "feat", Title: "a", Body: "b"})
			if applied, skipped := e.v.run(e.rec); len(applied) != 1 || applied[0].To != "IN_REVIEW" {
				t.Fatalf("applied %+v\nskipped %+v", applied, skipped)
			}
			repo := e.project
			if !jjProject {
				repo = filepath.Join(e.rec.Run.PublisherDir, "o", "r")
			}
			// IN_REVIEW: the published commit is still there.
			if got := e.do(e.jj, "", "-R", repo, "--ignore-working-copy", "log", "--no-graph", "-r", e.originHas("feat"), "-T", "description"); got != "feat\n" {
				t.Errorf("the published commit is %q", got)
			}

			// The PR merges and its branch goes; the developer fetches.
			e.do(e.git, "", "--git-dir", e.origin, "update-ref", "refs/heads/main", e.originHas("feat"))
			e.do(e.git, "", "--git-dir", e.origin, "update-ref", "-d", "refs/heads/feat")
			if jjProject {
				e.do(e.jj, "", "-R", e.project, "--ignore-working-copy", "git", "fetch")
			} else {
				e.do(e.git, e.project, "fetch", "--prune")
			}
			if pub := e.close(jjProject); pub != "" {
				e.do(e.jj, "", "-R", pub, "--ignore-working-copy", "git", "import")
				if got := e.offTrunk(pub); got != "" {
					t.Errorf("the publisher's repository holds:\n%s", got)
				}
				if got := e.do(e.git, "", "-C", e.project, "for-each-ref", "refs/heads/qm/"); got != "" {
					t.Errorf("the project holds:\n%s", got)
				}
				return
			}
			if got := e.offTrunk(e.project); got != "" {
				t.Errorf("the project holds:\n%s", got)
			}
		})
	}
}

// Closing a refused run leaves none of its commits, nor the version the worker replaced; a
// commit the developer bookmarked is left alone.
func TestCloseRefusedRunLeavesNoCommit(t *testing.T) {
	t.Parallel()
	for _, jjProject := range []bool{true, false} {
		name := map[bool]string{true: "jj", false: "git"}[jjProject]
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newPubEnvOf(t, jjProject)
			e.pol.Deny = append(e.pol.Deny, "secret.txt")
			deny := map[string]string{"secret.txt": "x\n"}
			if jjProject {
				e.commit("main", "first", map[string]string{"a.txt": "a\n"})
				e.commit("first", "feat", deny)
			} else {
				e.gitCommit("main", "feat", deny)
			}
			e.report(publish.Change{Bookmark: "feat", Title: "a", Body: "b"})
			if applied, skipped := e.v.run(e.rec); len(applied) != 1 || applied[0].To != "WAITING" {
				t.Fatalf("applied %+v\nskipped %+v", applied, skipped)
			}
			repo := e.project
			if !jjProject {
				repo = filepath.Join(e.rec.Run.PublisherDir, "o", "r")
			}
			if jjProject {
				// The worker rewrites what was fetched, and it is fetched again.
				e.do(e.jj, "", "-R", e.ws, "describe", "-r", "feat", "-m", "feat, reworded")
				e.do(e.jj, "", "-R", e.project, "--ignore-working-copy", "bookmark", "create", "mine", "-r", "qm/issue-7/feat-") // the developer keeps "first"
				if err := e.rec.deps().JJFetch(t.Context(), e.project, e.ws, "issue-7"); err != nil {
					t.Fatal(err)
				}
				if got := e.offTrunk(repo); strings.Contains(got, "divergent") || !strings.Contains(got, "feat, reworded") {
					t.Errorf("after the second fetch:\n%s", got)
				}
			}
			e.close(jjProject)
			want := ""
			if jjProject {
				want = "first\n"
			}
			if got := e.offTrunk(repo); got != want {
				t.Errorf("the repository holds %q, want %q", got, want)
			}
		})
	}
}
