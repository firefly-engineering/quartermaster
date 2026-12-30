package run

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/firefly-engineering/quartermaster/worklog/internal/dispatch"
	"github.com/firefly-engineering/quartermaster/worklog/internal/environment"
	"github.com/firefly-engineering/quartermaster/worklog/internal/environment/environmenttest"
	"github.com/firefly-engineering/quartermaster/worklog/internal/hosttools"
	"github.com/firefly-engineering/quartermaster/worklog/internal/publish"
)

// A run whose environment shares no directory with the host, and so has no checkout there, is
// published from what is handed over, and its commits are taken in again before it is removed.
func TestPublishWithNoCheckoutOnTheHost(t *testing.T) {
	t.Parallel()
	for name, jjProject := range map[string]bool{"jj": true, "git": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newPubEnvOf(t, jjProject)
			commit := e.gitCommit
			if jjProject {
				commit = e.commit
			}
			commit("main", "feat", map[string]string{"a.txt": "a\n"})
			file := filepath.Join(t.TempDir(), "run.bundle")
			e.do(e.git, "", "-C", e.ws, "bundle", "create", "-q", file, "--branches")
			bundle, err := os.ReadFile(file)
			if err != nil {
				t.Fatal(err)
			}
			report, err := json.Marshal(publish.Report{State: publish.ReportInReview, Summary: "done",
				Changes: []publish.Change{{Bookmark: "feat", Title: "a", Body: "b"}}})
			if err != nil {
				t.Fatal(err)
			}
			if err := os.RemoveAll(e.root); err != nil {
				t.Fatal(err)
			}
			env := environmenttest.New(t)
			env.Hold(dispatch.CheckoutAt(e.ws), environmenttest.Work{
				Store: environment.Own, Branches: []string{"feat"}, Bundle: bundle, Git: hosttools.Program(e.git, e.env),
				Files: map[environment.File][]byte{environment.Report: report},
			})
			e.rec.Environment = environment.Set{Default: env}
			e.pol.Format = []string{"sh", "-c", "echo formatted > a.txt"}

			applied, skipped := e.v.run(e.rec)
			if len(applied) != 1 || applied[0].To != "IN_REVIEW" || applied[0].PR != prURL(1) {
				t.Fatalf("applied %+v\nskipped %+v", applied, skipped)
			}
			if c := e.originHas("feat"); c == "" || !e.signed(c) {
				t.Errorf("origin's feat %q is missing or unsigned", c)
			} else if got := e.do(e.git, "", "--git-dir", e.origin, "show", c+":a.txt"); got != "formatted\n" {
				t.Errorf("origin's a.txt is %q", got)
			}
			e.close(jjProject)
			if left, _ := filepath.Glob(filepath.Join(e.rec.PublisherDir, ".fetch", "o", "r", "*")); len(left) != 0 {
				t.Errorf("the repository the run was fetched through is left: %q", left)
			}
		})
	}
}

// A run whose checkout is gone publishes nothing: a bookmark of the project's own with the name it
// reported is not taken for the run's.
func TestPublishOfAGoneCheckout(t *testing.T) {
	t.Parallel()
	e := newPubEnv(t)
	e.do(e.jj, "", "-R", e.project, "git", "fetch")
	e.do(e.jj, "", "-R", e.project, "new", "main@origin")
	e.write(filepath.Join(e.project, "mine.txt"), "mine\n")
	e.do(e.jj, "", "-R", e.project, "commit", "-m", "the developer's own")
	e.do(e.jj, "", "-R", e.project, "bookmark", "create", "feat", "-r", "@-")
	report, err := json.Marshal(publish.Report{State: publish.ReportInReview, Summary: "done",
		Changes: []publish.Change{{Bookmark: "feat", Title: "a", Body: "b"}}})
	if err != nil {
		t.Fatal(err)
	}
	env := environmenttest.New(t)
	env.Hold(dispatch.CheckoutAt(e.ws), environmenttest.Work{
		Store: environment.Gone, Branches: []string{"feat"}, Files: map[environment.File][]byte{environment.Report: report}})
	e.rec.Environment = environment.Set{Default: env}
	_, skipped := e.v.run(e.rec)
	if len(skipped) != 1 || !strings.Contains(skipped[0].Reason, "the run's checkout is gone") {
		t.Errorf("skipped %+v", skipped)
	}
	if c := e.originHas("feat"); c != "" {
		t.Errorf("the developer's feat was pushed: %s", c)
	}
}

// jjFetchRun makes its throwaway bare repository under PublisherDir and removes it afterwards;
// an empty PublisherDir fails with an error saying so rather than reading TMPDIR.
func TestJJFetchRunUsesPublisherDir(t *testing.T) {
	t.Parallel()
	setup := func(t *testing.T) (*pubEnv, *string) {
		t.Helper()
		e := newPubEnvOf(t, true)
		e.commit("main", "feat", map[string]string{"a.txt": "a\n"})
		e.report(publish.Change{Bookmark: "feat", Title: "a", Body: "b"})
		var handed string
		realGit := e.rec.as("o/r").Git
		setGit(&e.rec, func(ctx context.Context, args ...string) ([]byte, error) {
			if len(args) >= 4 && args[0] == "init" && args[2] == "--bare" {
				handed = args[3]
			}
			return realGit(ctx, args...)
		})
		return e, &handed
	}

	t.Run("made under PublisherDir and removed", func(t *testing.T) {
		t.Parallel()
		e, handed := setup(t)
		applied, skipped := e.v.run(e.rec)
		if len(applied) != 1 || applied[0].To != "IN_REVIEW" {
			t.Fatalf("applied %+v\nskipped %+v", applied, skipped)
		}
		want := filepath.Join(e.rec.PublisherDir, ".fetch", "o", "r", "issue-7")
		if *handed != want {
			t.Errorf("throwaway repo %q, want %q", *handed, want)
		}
		if _, err := os.Stat(*handed); !os.IsNotExist(err) {
			t.Errorf("throwaway repo %q still exists: %v", *handed, err)
		}
	})

	t.Run("empty PublisherDir refused", func(t *testing.T) {
		t.Parallel()
		e, handed := setup(t)
		e.rec.PublisherDir = ""
		applied, skipped := e.v.run(e.rec)
		if len(applied) != 1 || applied[0].Publish != PublishAwaiting || len(skipped) != 1 || !strings.Contains(skipped[0].Reason, "no state directory") {
			t.Fatalf("applied %+v\nskipped %+v, want awaiting publish with error naming missing state directory", applied, skipped)
		}
		if *handed != "" {
			t.Errorf("git init --bare ran at %q despite empty PublisherDir", *handed)
		}
	})
}
