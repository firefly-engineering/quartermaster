package dispatch

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
)

func TestHTTPSURL(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ in, want string }{
		{"git@github.com:o/r.git", "https://github.com/o/r.git"},
		{"github.com:o/r", "https://github.com/o/r"},
		{"ssh://git@github.com/o/r.git", "https://github.com/o/r.git"},
		{"ssh://git@github.com:22/o/r.git", "https://github.com/o/r.git"},
		{"https://github.com/o/r.git", "https://github.com/o/r.git"},
		{"git@gitlab.com:o/r.git", "git@gitlab.com:o/r.git"},
		{"ssh://git@example.com/o/r.git", "ssh://git@example.com/o/r.git"},
		{"/srv/git/r.git", "/srv/git/r.git"},
		{"../r", "../r"},
	} {
		if got := HTTPSURL(c.in); got != c.want {
			t.Errorf("HTTPSURL(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

// A sandboxed jj project's fresh checkout is a colocated clone of its origin, whose SSH URL is
// cloned over HTTPS, not a workspace of the project; .quartermaster/ is never tracked; a
// dispatch again reuses the clone and does not clone again.
func TestFreshSandboxedClonesJJ(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.sandboxed(t)
	ws := filepath.Join(f.root, "o", "r", "issue-11")
	res, err := f.d.Dispatch(context.Background(), date, ref(t, "o/r#11"), Fresh, "")
	if err != nil {
		t.Fatal(err)
	}
	if res.Reused || res.Workspace != ws {
		t.Errorf("result %+v", res)
	}
	if !IsClone(ws) {
		t.Errorf("%s is not a clone", ws)
	}
	if fi, err := os.Stat(filepath.Join(ws, ".git")); err != nil || !fi.IsDir() {
		t.Errorf("the clone is not colocated: %v", err)
	}
	if got := f.run(t, f.jjBin, "-R", f.jjRepo, "--ignore-working-copy", "workspace", "list"); strings.Contains(got, "issue-11") {
		t.Errorf("the project has a workspace for the clone:\n%s", got)
	}
	if _, err := os.Stat(filepath.Join(ws, "flake.nix")); err != nil {
		t.Errorf("the clone holds no trunk: %v", err)
	}

	// The report and anything else under .quartermaster/ stays out of the working-copy commit.
	write(t, filepath.Join(ws, ".quartermaster", "report.json"), "{}\n")
	write(t, filepath.Join(ws, "work.txt"), "w\n")
	got := f.run(t, f.jjBin, "-R", ws, "diff", "--summary")
	if !strings.Contains(got, "work.txt") || strings.Contains(got, ".quartermaster") {
		t.Errorf("working-copy diff:\n%s", got)
	}

	// Reused as it is: with the origin gone, a second clone would fail, and the work stays.
	f.run(t, f.jjBin, "-R", f.jjRepo, "git", "remote", "remove", "origin")
	f.set(t, "r-11", func(r *record.Record) { r.State, r.Summary = note.Waiting, "stuck: x" })
	res, err = f.d.Dispatch(context.Background(), date, ref(t, "o/r#11"), Fresh, "")
	if err != nil || !res.Reused {
		t.Fatalf("again: %+v %v", res, err)
	}
	if _, err := os.Stat(filepath.Join(ws, "work.txt")); err != nil {
		t.Errorf("the clone was made again: %v", err)
	}
}

// A sandboxed git project's checkout is a clone on the branch named after the checkout; an
// unsandboxed harness still gets a worktree.
func TestCloneGit(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.withOrigin(t, f.gitRepo, "o/g")
	ws := filepath.Join(f.root, "o", "g", "issue-5")
	// The sandbox's own preparation does not yet take a git project, so the clone is made direct.
	for _, want := range []bool{false, true} {
		reused, err := f.d.workspace(context.Background(), f.gitRepo, ws, "issue-5", true)
		if err != nil || reused != want {
			t.Fatalf("reused %v, %v; want %v", reused, err, want)
		}
	}
	if !IsClone(ws) {
		t.Fatalf("%s is not a clone", ws)
	}
	if b := strings.TrimSpace(f.run(t, f.gitBin, "-C", ws, "branch", "--show-current")); b != "issue-5" {
		t.Errorf("branch %q", b)
	}
	write(t, filepath.Join(ws, ".quartermaster", "report.json"), "{}\n")
	if got := f.run(t, f.gitBin, "-C", ws, "status", "--porcelain"); got != "" {
		t.Errorf("status:\n%s", got)
	}
	if got := f.run(t, f.gitBin, "-C", f.gitRepo, "worktree", "list"); strings.Contains(got, "issue-5") {
		t.Errorf("the project has a worktree for the clone:\n%s", got)
	}
}

// A workspace and an unsandboxed worktree are not clones.
func TestFreshUnsandboxedIsNoClone(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	for _, r := range []string{"o/r#11", "o/g#5"} {
		res, err := f.d.Dispatch(context.Background(), date, ref(t, r), Fresh, "")
		if err != nil {
			t.Fatal(err)
		}
		if IsClone(res.Workspace) {
			t.Errorf("%s is told a clone", res.Workspace)
		}
	}
}

// A failed clone leaves nothing at the checkout; an origin-less project is named.
func TestFreshSandboxedNoOrigin(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.sandboxed(t)
	f.run(t, f.jjBin, "-R", f.jjRepo, "git", "remote", "remove", "origin")
	_, err := f.d.Dispatch(context.Background(), date, ref(t, "o/r#11"), Fresh, "")
	if err == nil || !strings.Contains(err.Error(), "no origin remote") {
		t.Fatalf("err %v", err)
	}
	if f.started() || f.records(t) != f.initial {
		t.Error("dispatch went on")
	}
}

// A checkout of the run at the path is kept as it is, of either kind, whatever the harness's
// sandbox is by the time of the dispatch again.
func TestFreshReusesEitherKind(t *testing.T) {
	t.Parallel()
	waiting := func(r *record.Record) { r.State, r.Summary = note.Waiting, "stuck: x" }
	t.Run("a clone, the sandbox now off", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		f.sandboxed(t)
		if _, err := f.d.Dispatch(context.Background(), date, ref(t, "o/r#11"), Fresh, ""); err != nil {
			t.Fatal(err)
		}
		h := f.d.Config.Harness["glm"]
		h.Sandbox = ""
		f.d.Config.Harness["glm"] = h
		f.set(t, "r-11", waiting)
		res, err := f.d.Dispatch(context.Background(), date, ref(t, "o/r#11"), Fresh, "")
		if err != nil || !res.Reused || !IsClone(res.Workspace) {
			t.Fatalf("%+v %v", res, err)
		}
	})
	t.Run("a workspace, the sandbox now on", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		if _, err := f.d.Dispatch(context.Background(), date, ref(t, "o/r#11"), Fresh, ""); err != nil {
			t.Fatal(err)
		}
		f.sandboxed(t)
		f.set(t, "r-11", waiting)
		res, err := f.d.Dispatch(context.Background(), date, ref(t, "o/r#11"), Fresh, "")
		if err != nil || !res.Reused || IsClone(res.Workspace) {
			t.Fatalf("%+v %v", res, err)
		}
	})
}
