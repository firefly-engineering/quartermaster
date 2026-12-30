package run

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/firefly-engineering/quartermaster/worklog/internal/publish"
	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
	"github.com/firefly-engineering/quartermaster/worklog/internal/runlog"
)

const workflow = ".github/workflows/ci.yml"

// A run refused for a file keeps its line counts, and its diff is read from the run's clone, that
// file alone, with no control character and whatever attributes the run gives it. Nothing is left.
func TestRefusedDiff(t *testing.T) {
	t.Parallel()
	for name, jjProject := range map[string]bool{"jj": true, "git": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newPubEnvOf(t, jjProject)
			files := map[string]string{workflow: "on: push\n\tname: \x1b[2J\u202ex\n", "a.txt": "not refused\n", ".gitattributes": "* -diff\n"}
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
			f := r.Refusal
			if r.Phase != record.PhaseRefused || f == nil || f.Count != 1 || !slices.Equal(f.Paths, []runlog.ChangedPath{{Path: workflow, Added: 2}}) {
				t.Fatalf("phase %q, refusal %+v (%s)", r.Phase, f, r.Summary)
			}
			lines, err := e.rec.RefusedDiff(t.Context(), r)
			if err != nil {
				t.Fatal(err)
			}
			diff := strings.Join(lines, "\n")
			if !strings.Contains(diff, "+on: push\n+    name: \uFFFD[2J\uFFFDx") || strings.Contains(diff, "not refused") || strings.ContainsAny(diff, "\x1b\u202e\t") {
				t.Errorf("diff %q", diff)
			}
			if left := entries(t, filepath.Join(e.rec.PublisherDir, ".diff")); len(left) != 0 {
				t.Errorf("left %q", left)
			}

			if err := os.RemoveAll(e.ws); err != nil {
				t.Fatal(err)
			}
			if _, err := e.rec.RefusedDiff(t.Context(), r); err == nil || !strings.Contains(err.Error(), "gone") {
				t.Errorf("with no checkout: %v", err)
			}
			r.Refusal.Head = "--output=x"
			if _, err := e.rec.RefusedDiff(t.Context(), r); err == nil || !strings.Contains(err.Error(), "names no commit") {
				t.Errorf("an option for a commit: %v", err)
			}
		})
	}
}

// A file too large to read whole is only said to differ, and one the record cannot name is told of
// rather than left out in silence.
func TestRefusedDiffSaysWhatItLeavesOut(t *testing.T) {
	t.Parallel()
	e := newPubEnvOf(t, false) // jj takes no file this large
	if err := os.MkdirAll(filepath.Join(e.ws, filepath.Dir(workflow)), 0o755); err != nil {
		t.Fatal(err)
	}
	e.gitCommit("main", "feat", map[string]string{workflow: strings.Repeat("x\n", 1<<20)})
	e.report(publish.Change{Bookmark: "feat", Title: "one", Body: "body"})
	e.v.run(e.rec)
	r := e.v.get("r-7")
	lines, err := e.rec.RefusedDiff(t.Context(), r)
	if err != nil || len(lines) > 10 || !strings.Contains(strings.Join(lines, "\n"), "Binary files") {
		t.Errorf("%d lines, %v", len(lines), err)
	}
	r.Refusal.Count = 7
	if lines, err = e.rec.RefusedDiff(t.Context(), r); err != nil || lines[len(lines)-1] != "(6 more files it was stopped for are not shown)" {
		t.Errorf("%q, %v", lines, err)
	}
	r.Refusal.Count = 1
	r.Refusal.Paths = append(r.Refusal.Paths, runlog.ChangedPath{Path: "a\uFFFD.yml"})
	if lines, err = e.rec.RefusedDiff(t.Context(), r); err != nil || !strings.Contains(lines[len(lines)-1], "a\uFFFD.yml is not text") {
		t.Errorf("%q, %v", lines, err)
	}
	r.Refusal.Paths = r.Refusal.Paths[1:]
	if lines, err = e.rec.RefusedDiff(t.Context(), r); err == nil {
		t.Errorf("no change found, yet %q", lines)
	}
}

// What a killed read left is removed by a later one, and a read under way is left alone.
func TestSweepDiffs(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	for name, age := range map[string]time.Duration{"old": 2 * diffKept, "new": 0} {
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Join(p, "objects"), 0o755); err != nil {
			t.Fatal(err)
		}
		if at := time.Now().Add(-age); os.Chtimes(p, at, at) != nil {
			t.Fatal("no time set")
		}
	}
	if err := sweep(dir, diffKept); err != nil {
		t.Fatal(err)
	}
	if left := entries(t, dir); !slices.Equal(left, []string{"new"}) {
		t.Errorf("left %q", left)
	}
}

func TestDiffIsCapped(t *testing.T) {
	t.Parallel()
	got := diffLines(strings.Repeat("+x\n", maxDiffLines+7) + strings.Repeat("y", 9))
	if len(got) != maxDiffLines+1 || got[maxDiffLines] != "(8 more lines are not shown)" {
		t.Errorf("%d lines, the last %q", len(got), got[len(got)-1])
	}
	if got := diffLines(strings.Repeat("y", maxDiffLine+1)); len(got) != 1 || got[0] != strings.Repeat("y", maxDiffLine)+"..." {
		t.Errorf("a long line: %q", got)
	}
}

// A force is for the changes the refusal was about: others are judged by the gates again.
func TestForceIsForTheRefusedChanges(t *testing.T) {
	t.Parallel()
	e := newPubEnv(t)
	e.commit("main", "feat", map[string]string{workflow: "a\n"})
	e.report(publish.Change{Bookmark: "feat", Title: "one", Body: "body"})
	e.v.run(e.rec)
	was := e.v.get("r-7").Refusal
	e.commit("feat", "feat", map[string]string{".github/workflows/more.yml": "b\n"})
	e.report(publish.Change{Bookmark: "feat", Title: "one", Body: "body"}) // the same, which the new commit's checkout dropped
	force := func(head string) Result {
		t.Helper()
		d := e.rec
		d.Store, d.Date = e.v.store, date
		res, err := d.Settle(t.Context(), e.v.get("r-7"), nil, Ask{Publish: true, Force: true, Head: head})
		if err != nil || res.Why != "" {
			t.Fatalf("%q, %v", res.Why, err)
		}
		return res
	}
	res := force(was.Head)
	now := e.v.get("r-7")
	if now.Phase != record.PhaseRefused || now.Refusal.Count != 2 || now.Refusal.Head == was.Head || len(res.Warnings) != 1 || e.originHas("feat") != "" {
		t.Fatalf("phase %q, refusal %+v, warnings %q", now.Phase, now.Refusal, res.Warnings)
	}
	force(now.Refusal.Head)
	if r := e.v.get("r-7"); r.Phase != record.PhasePublished || r.Refusal != nil {
		t.Errorf("phase %q, refusal %+v (%s)", r.Phase, r.Refusal, r.Summary)
	}
}

// A force is for the gates that were confirmed: when another refuses since, the run is stopped again,
// and its record names both.
func TestForceIsForTheConfirmedGates(t *testing.T) {
	t.Parallel()
	e := newPubEnv(t)
	e.commit("main", "feat", map[string]string{workflow: "a\n", "b.txt": "b\n"})
	e.report(publish.Change{Bookmark: "feat", Title: "one", Body: "body"})
	e.v.run(e.rec)
	e.pol.MaxFiles = 1 // tightened after the stop
	force := func(past ...string) Result {
		t.Helper()
		d := e.rec
		d.Store, d.Date = e.v.store, date
		r := e.v.get("r-7")
		res, err := d.Settle(t.Context(), r, nil, Ask{Publish: true, Force: true, Head: r.Refusal.Head, Past: past})
		if err != nil || res.Why != "" {
			t.Fatalf("%q, %v", res.Why, err)
		}
		return res
	}
	res := force("deny")
	if r := e.v.get("r-7"); !r.ToReview() || r.Gate != "deny" || !r.Refusal.Oversize || len(res.Warnings) != 1 || !strings.Contains(res.Warnings[0], "size gate") || e.originHas("feat") != "" {
		t.Fatalf("phase %q, gate %q, refusal %+v, warnings %q", r.Phase, r.Gate, r.Refusal, res.Warnings)
	}
	force("deny", "size")
	if r := e.v.get("r-7"); r.Phase != record.PhasePublished || !slices.Equal(r.Forced, []string{"deny", "size"}) {
		t.Errorf("phase %q, forced %q (%s)", r.Phase, r.Forced, r.Summary)
	}
}
