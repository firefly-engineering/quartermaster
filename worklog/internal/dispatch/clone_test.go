package dispatch

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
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

// A sandboxed jj project's fresh checkout is a colocated clone of the main checkout, made with no
// network and its objects hardlinked, at trunk, whose origin is the project's SSH URL over HTTPS,
// not a workspace of the project; .quartermaster/ is never tracked; a dispatch again reuses the
// clone and does not clone again.
func TestFreshSandboxedClonesJJ(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.sandboxed(t)
	// With the origin gone, a clone that reached the network would fail.
	gone := f.bare + ".gone"
	if err := os.Rename(f.bare, gone); err != nil {
		t.Fatal(err)
	}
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
	trunk := f.run(t, f.jjBin, "-R", f.jjRepo, "--ignore-working-copy", "log", "-r", "main", "--no-graph", "-T", "commit_id")
	if got := f.run(t, f.jjBin, "-R", ws, "log", "-r", "@-", "--no-graph", "-T", "commit_id"); got != trunk {
		t.Errorf("the clone's @- is %s, want trunk %s", got, trunk)
	}
	if got := f.run(t, f.gitBin, "-C", ws, "config", "remote.origin.url"); strings.TrimSpace(got) != "https://github.com/o/r.git" {
		t.Errorf("origin %q", got)
	}
	if !hardlinked(t, filepath.Join(ws, ".git", "objects")) {
		t.Error("the clone shares no object with the project by hardlink")
	}

	// The report and anything else under .quartermaster/ stays out of the working-copy commit.
	write(t, filepath.Join(ws, ".quartermaster", "report.json"), "{}\n")
	write(t, filepath.Join(ws, "work.txt"), "w\n")
	got := f.run(t, f.jjBin, "-R", ws, "diff", "--summary")
	if !strings.Contains(got, "work.txt") || strings.Contains(got, ".quartermaster") {
		t.Errorf("working-copy diff:\n%s", got)
	}

	// Reused as it is: the work stays. A dispatch again fetches origin for its bundle, so it is back.
	if err := os.Rename(gone, f.bare); err != nil {
		t.Fatal(err)
	}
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
		reused, err := f.d.workspace(context.Background(), "o/g", f.gitRepo, ws, "issue-5", config.CheckoutClone)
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

// A workspace and an unsandboxed worktree are not clones, and sandbox_checkout changes nothing
// for an unsandboxed harness.
func TestFreshUnsandboxedIsNoClone(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	for _, repo := range []string{"o/r", "o/g"} {
		p := f.d.Config.Projects.Repos[repo]
		p.SandboxCheckout = config.CheckoutWorkspace
		f.d.Config.Projects.Repos[repo] = p
	}
	for _, r := range []string{"o/r#11", "o/g#5"} {
		res, err := f.d.Dispatch(context.Background(), date, ref(t, r), Fresh, "")
		if err != nil {
			t.Fatal(err)
		}
		if IsClone(res.Workspace) {
			t.Errorf("%s is told a clone", res.Workspace)
		}
	}
	if b, _ := os.ReadFile(filepath.Join(f.gitDir(t, f.jjRepo), "info", "exclude")); strings.Contains(string(b), excluded) {
		t.Errorf("an unsandboxed run excluded %s in the project", excluded)
	}
}

// A sandboxed jj project with sandbox_checkout = "workspace" gets a jj workspace of the main
// checkout, with .quartermaster/ excluded once in the project's store, and a policy that grants
// the store beside the workspace; a git project with it is refused.
func TestFreshSandboxedWorkspace(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	_, _, dir := f.sandboxed(t)
	f.d.Config.Projects.Repos["o/r"] = config.Project{Path: f.jjRepo, SandboxCheckout: config.CheckoutWorkspace}
	ws := filepath.Join(f.root, "o", "r", "issue-11")

	// On Linux playpen has no exclusions: refused before a checkout is made.
	f.d.Sandbox.System = "x86_64-linux"
	_, err := f.d.Dispatch(context.Background(), date, ref(t, "o/r#11"), Fresh, "")
	if err == nil || !strings.Contains(err.Error(), "only keep them read-only on macOS") {
		t.Fatalf("linux: %v", err)
	}
	if got := f.run(t, f.jjBin, "-R", f.jjRepo, "--ignore-working-copy", "workspace", "list"); strings.Contains(got, "issue-11") {
		t.Errorf("linux: a workspace was added:\n%s", got)
	}
	if _, err := os.Lstat(ws); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("linux: %s was made: %v", ws, err)
	}
	f.d.Sandbox.System = "aarch64-darwin"
	for range 2 {
		res, err := f.d.Dispatch(context.Background(), date, ref(t, "o/r#11"), Fresh, "")
		if err != nil {
			t.Fatal(err)
		}
		if res.Workspace != ws || IsClone(ws) {
			t.Fatalf("result %+v, clone %v", res, IsClone(ws))
		}
		f.set(t, "r-11", func(r *record.Record) { r.State, r.Summary = note.Waiting, "stuck: x" })
	}
	if got := f.run(t, f.jjBin, "-R", f.jjRepo, "--ignore-working-copy", "workspace", "list"); !strings.Contains(got, "issue-11") {
		t.Errorf("no workspace issue-11:\n%s", got)
	}
	b, err := os.ReadFile(filepath.Join(f.gitDir(t, f.jjRepo), "info", "exclude"))
	if err != nil || strings.Count(string(b), excluded) != 1 {
		t.Errorf("exclude %q, %v; want %s once", b, err, excluded)
	}
	write(t, filepath.Join(ws, ".quartermaster", "report.json"), "{}\n")
	if got := f.run(t, f.jjBin, "-R", ws, "diff", "--summary"); strings.Contains(got, ".quartermaster") {
		t.Errorf("working-copy diff:\n%s", got)
	}
	policy, err := os.ReadFile(filepath.Join(dir, "runs", "o", "r", "issue-11", "policy.yaml"))
	if err != nil || !strings.Contains(string(policy), "path: "+filepath.Join(f.jjRepo, ".jj", "repo")+"\n        mode: readwrite") {
		t.Errorf("policy %s, %v: want the project's store granted", policy, err)
	}
	for _, x := range []string{".jj/repo/config.toml", ".jj/repo/store/git_target", ".git/config", ".git/hooks"} {
		path := filepath.Join(f.jjRepo, x)
		if !strings.Contains(string(policy), "- path: "+path+"\n            classes: [write]") {
			t.Errorf("policy does not exclude %s:\n%s", x, policy)
		}
		if _, err := os.Lstat(path); err != nil {
			t.Errorf("excluded %s does not exist: %v", x, err)
		}
	}

	_, err = f.d.workspace(context.Background(), "o/g", f.gitRepo, filepath.Join(f.root, "o", "g", "issue-5"), "issue-5", config.CheckoutWorkspace)
	if err == nil || !strings.Contains(err.Error(), "is a git checkout") {
		t.Errorf("git project: %v", err)
	}
}

// gitDir is the git directory of the project at path.
func (f *fixture) gitDir(t *testing.T, path string) string {
	t.Helper()
	return strings.TrimSpace(f.run(t, f.jjBin, "-R", path, "--ignore-working-copy", "git", "root"))
}

// hardlinked reports whether a file under dir has another link.
func hardlinked(t *testing.T, dir string) bool {
	t.Helper()
	found := false
	err := filepath.WalkDir(dir, func(path string, e fs.DirEntry, err error) error {
		if err != nil || e.IsDir() || found {
			return err
		}
		fi, err := e.Info()
		if err != nil {
			return err
		}
		if st, ok := fi.Sys().(*syscall.Stat_t); ok && st.Nlink > 1 {
			found = true
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return found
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

// A dispatch again of a sandboxed run brings origin's branches as they are now into its clone,
// as a bundle file, and tells the worker how to take them, ahead of the report closing line. No
// git of the clone's runs: its fsmonitor would leave a mark.
func TestFreshSandboxedAgainBundlesOrigin(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.sandboxed(t)
	res, err := f.d.Dispatch(context.Background(), date, ref(t, "o/r#11"), Fresh, "")
	if err != nil {
		t.Fatal(err)
	}
	ws := res.Workspace
	if _, err := os.Stat(filepath.Join(ws, OriginBundle)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a new clone got a bundle: %v", err)
	}
	mark := filepath.Join(t.TempDir(), "ran")
	f.run(t, f.gitBin, "-C", ws, "config", "core.fsmonitor", "touch "+mark)

	// origin's main moves on.
	other := filepath.Join(t.TempDir(), "other")
	f.run(t, f.gitBin, "clone", "-q", "https://github.com/o/r.git", other)
	f.run(t, f.gitBin, "-C", other, "commit", "-q", "--allow-empty", "-m", "moved")
	f.run(t, f.gitBin, "-C", other, "push", "-q", "origin", "HEAD:main")
	head := strings.TrimSpace(f.run(t, f.gitBin, "-C", other, "rev-parse", "HEAD"))

	f.set(t, "r-11", func(r *record.Record) { r.State, r.Summary = note.InReview, "https://github.com/o/r/pull/11" })
	res, err = f.d.Dispatch(context.Background(), date, ref(t, "o/r#11"), Fresh, "rebase it")
	if err != nil || !res.Reused {
		t.Fatalf("%+v %v", res, err)
	}
	heads := f.run(t, f.gitBin, "bundle", "list-heads", filepath.Join(ws, OriginBundle))
	if !strings.Contains(heads, head+" refs/remotes/origin/main") {
		t.Errorf("bundle heads:\n%s\nwant %s on refs/remotes/origin/main", heads, head)
	}
	w := f.rex.Writes()
	i, j, k := strings.LastIndex(w, "rebase it"), strings.LastIndex(w, "origin.bundle"), strings.LastIndex(w, "Then stop.")
	if i < 0 || j < i || k < j {
		t.Errorf("want the instruction, the bundle note, then the report closing line:\n%s", w)
	}
	if _, err := os.Stat(mark); err == nil {
		t.Error("git ran in the clone")
	}
}

// A clone of a project that holds qm/... bookmarks carries none of them, whatever the project
// holds, and in a jj clone trunk() resolves to the fork commit on the default branch with no
// warning (including a non-standard default branch).
func TestCloneExcludesQMBookmarksAndResolvesTrunk(t *testing.T) {
	t.Parallel()
	t.Run("jj project with qm/old/main and no local main", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		f.sandboxed(t)
		// Drop local main (keeping main@origin) and plant qm/... bookmarks at trunk, as a
		// project with leftover fetch-back bookmarks looks in practice.
		f.run(t, f.jjBin, "-R", f.jjRepo, "bookmark", "forget", "main")
		f.run(t, f.jjBin, "-R", f.jjRepo, "bookmark", "create", "qm/old/main", "-r", "main@origin")
		f.run(t, f.jjBin, "-R", f.jjRepo, "bookmark", "create", "qm/issue-485/qm/issue-468/main", "-r", "main@origin")
		trunk := strings.TrimSpace(f.run(t, f.jjBin, "-R", f.jjRepo, "--ignore-working-copy", "log", "-r", "main@origin", "--no-graph", "-T", "commit_id"))

		ws := filepath.Join(f.root, "o", "r", "issue-11")
		if _, err := f.d.workspace(context.Background(), "o/r", f.jjRepo, ws, "issue-11", config.CheckoutClone); err != nil {
			t.Fatal(err)
		}
		if got := f.run(t, f.jjBin, "-R", ws, "bookmark", "list", "--all-remotes"); strings.Contains(got, "qm/") {
			t.Errorf("clone holds qm/ bookmark:\n%s", got)
		}
		if got := f.run(t, f.gitBin, "-C", ws, "for-each-ref"); strings.Contains(got, "qm/") {
			t.Errorf("clone git refs hold qm/:\n%s", got)
		}
		got := f.run(t, f.jjBin, "-R", ws, "log", "-r", "trunk()", "--no-graph", "-T", "commit_id")
		if strings.TrimSpace(got) != trunk || strings.Contains(got, "Warning") {
			t.Errorf("jj log -r 'trunk()' = %q, want %q with no warning", got, trunk)
		}
	})

	t.Run("jj project with non-standard default branch develop", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		bare := filepath.Join(t.TempDir(), "origin-dev.git")
		seed := filepath.Join(t.TempDir(), "seed-dev")
		f.run(t, f.gitBin, "init", "-q", "-b", "develop", seed)
		f.run(t, f.gitBin, "-C", seed, "commit", "-q", "--allow-empty", "-m", "old")
		f.run(t, f.gitBin, "-C", seed, "branch", "old")
		f.run(t, f.gitBin, "-C", seed, "commit", "-q", "--allow-empty", "-m", "base")
		f.run(t, f.gitBin, "clone", "-q", "--bare", seed, bare)
		proj := filepath.Join(t.TempDir(), "proj-dev")
		f.run(t, f.jjBin, "git", "clone", "--colocate", bare, proj)
		// Plant a stale origin/HEAD on a different branch to verify jj's trunk() wins over it.
		f.run(t, f.gitBin, "-C", proj, "symbolic-ref", "refs/remotes/origin/HEAD", "refs/remotes/origin/old")
		f.run(t, f.jjBin, "-R", proj, "bookmark", "forget", "develop")
		f.run(t, f.jjBin, "-R", proj, "bookmark", "create", "qm/old/develop", "-r", "develop@origin")
		trunk := strings.TrimSpace(f.run(t, f.jjBin, "-R", proj, "--ignore-working-copy", "log", "-r", "trunk()", "--no-graph", "-T", "commit_id"))

		ws := filepath.Join(f.root, "o", "dev", "issue-12")
		if _, err := f.d.workspace(context.Background(), "o/dev", proj, ws, "issue-12", config.CheckoutClone); err != nil {
			t.Fatal(err)
		}
		if got := f.run(t, f.jjBin, "-R", ws, "bookmark", "list", "--all-remotes"); strings.Contains(got, "qm/") {
			t.Errorf("clone holds qm/ bookmark:\n%s", got)
		}
		got := f.run(t, f.jjBin, "-R", ws, "log", "-r", "trunk()", "--no-graph", "-T", "commit_id")
		if strings.TrimSpace(got) != trunk || strings.Contains(got, "Warning") {
			t.Errorf("jj log -r 'trunk()' = %q, want %q with no warning", got, trunk)
		}
	})

	t.Run("git project with qm/old/main", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		f.withOrigin(t, f.gitRepo, "o/g")
		f.run(t, f.gitBin, "-C", f.gitRepo, "branch", "qm/old/main", "HEAD")
		f.run(t, f.gitBin, "-C", f.gitRepo, "checkout", "-q", "qm/old/main")
		ws := filepath.Join(f.root, "o", "g", "issue-5")
		if _, err := f.d.workspace(context.Background(), "o/g", f.gitRepo, ws, "issue-5", config.CheckoutClone); err != nil {
			t.Fatal(err)
		}
		if got := f.run(t, f.gitBin, "-C", ws, "for-each-ref"); strings.Contains(got, "qm/") {
			t.Errorf("git clone refs hold qm/:\n%s", got)
		}
		if b := strings.TrimSpace(f.run(t, f.gitBin, "-C", ws, "branch", "--show-current")); b != "issue-5" {
			t.Errorf("branch %q, want issue-5", b)
		}
	})
}
