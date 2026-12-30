package run

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/firefly-engineering/quartermaster/worklog/internal/dispatch"
	"github.com/firefly-engineering/quartermaster/worklog/internal/environment"
	"github.com/firefly-engineering/quartermaster/worklog/internal/environment/environmenttest"
	"github.com/firefly-engineering/quartermaster/worklog/internal/hosttools"
	"github.com/firefly-engineering/quartermaster/worklog/internal/publish"
	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
)

// The run's whole change is read from a repository of its own, the project having none of its commits,
// with nothing of the run's applied to it; its path is the same at the next review, and one is open at a
// time.
func TestReviewCopy(t *testing.T) {
	t.Parallel()
	for name, jjProject := range map[string]bool{"jj": true, "git": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newPubEnvOf(t, jjProject)
			files := map[string]string{workflow: "on: push\n", "a.txt": "not refused\n", ".gitattributes": "* -diff\n"}
			if jjProject {
				e.commit("main", "feat", files)
			} else {
				if err := os.MkdirAll(filepath.Join(e.ws, filepath.Dir(workflow)), 0o755); err != nil {
					t.Fatal(err)
				}
				e.gitCommit("main", "feat", files)
			}
			e.report(publish.Change{Bookmark: "feat", Title: "one", Body: "body"})
			e.v.run(e.rec)
			r := e.v.get("r-7")
			if !r.ToReview() || !strings.HasPrefix(r.Summary, record.ToReviewPrefix+" deny: ") {
				t.Fatalf("phase %q, gate %q (%s)", r.Phase, r.Gate, r.Summary)
			}

			c, err := e.rec.ReviewCopy(t.Context(), r)
			if err != nil {
				t.Fatal(err)
			}
			diff := e.do(e.git, c.Dir, "diff", c.Range)
			if !strings.Contains(diff, "+on: push") || !strings.Contains(diff, "+not refused") {
				t.Errorf("diff %q", diff)
			}
			if left := entries(t, c.Dir); len(left) != 1 || left[0] != ".git" {
				t.Errorf("the copy holds %q", left)
			}
			if _, err := e.rec.ReviewCopy(t.Context(), r); err == nil || !strings.Contains(err.Error(), "already") {
				t.Errorf("a second review at once: %v", err)
			}
			if err := c.Close(); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(c.Dir); !os.IsNotExist(err) {
				t.Errorf("the copy is left: %v", err)
			}
			again, err := e.rec.ReviewCopy(t.Context(), r)
			if err != nil || again.Dir != c.Dir {
				t.Errorf("again at %q, not %q: %v", again.Dir, c.Dir, err)
			}
			if err := again.Close(); err != nil {
				t.Error(err)
			}

			r.Refusal.Head = strings.Repeat("0", 39) + "1"
			if _, err := e.rec.ReviewCopy(t.Context(), r); err == nil {
				t.Error("a commit the run does not have")
			}
			if err := os.RemoveAll(e.ws); err != nil {
				t.Fatal(err)
			}
			if _, err := e.rec.ReviewCopy(t.Context(), r); err == nil || !strings.Contains(err.Error(), "gone") {
				t.Errorf("with no checkout: %v", err)
			}
		})
	}
}

// A run made in a guest or on another machine, with no checkout here, is reviewed alike: its commits
// are taken from what its environment hands over.
func TestReviewCopyWithNoCheckoutOnTheHost(t *testing.T) {
	t.Parallel()
	e := newPubEnv(t)
	e.commit("main", "feat", map[string]string{workflow: "on: push\n"})
	e.report(publish.Change{Bookmark: "feat", Title: "one", Body: "body"})
	e.v.run(e.rec)
	r := e.v.get("r-7")
	if !r.ToReview() {
		t.Fatalf("phase %q, gate %q (%s)", r.Phase, r.Gate, r.Summary)
	}
	file := filepath.Join(t.TempDir(), "run.bundle")
	e.do(e.git, "", "-C", e.ws, "bundle", "create", "-q", file, "--branches")
	bundle, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(e.root); err != nil {
		t.Fatal(err)
	}
	env := environmenttest.New(t)
	env.Hold(dispatch.CheckoutAt(e.ws), environmenttest.Work{
		Store: environment.Own, Branches: []string{"feat"}, Bundle: bundle, Git: hosttools.Program(e.git, e.env)})
	e.rec.Environment = environment.Set{Default: env}

	c, err := e.rec.ReviewCopy(t.Context(), r)
	if err != nil {
		t.Fatal(err)
	}
	if diff := e.do(e.git, c.Dir, "diff", c.Range); !strings.Contains(diff, "+on: push") {
		t.Errorf("diff %q", diff)
	}
	if err := c.Close(); err != nil {
		t.Error(err)
	}
}
