package refresh

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/firefly-engineering/quartermaster/internal/exectest"
	"github.com/firefly-engineering/quartermaster/internal/rex/rextest"
	"github.com/firefly-engineering/quartermaster/internal/tracker"
	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/hosttools"
)

// cloneEnv is a project o/r, a jj or git checkout cloned from a bare origin, a tool environment
// that reads no user config, and the gatherer that removes checkouts, with real jj and git.
type cloneEnv struct {
	t       *testing.T
	env     []string
	jj, git string
	root    string // the workspace root
	project string
	origin  string
	g       *gatherer
}

func newCloneEnv(t *testing.T, jjProject bool) *cloneEnv {
	t.Helper()
	e := &cloneEnv{t: t, root: filepath.Join(t.TempDir(), "ws")}
	var err error
	if e.jj, err = exec.LookPath("jj"); err != nil {
		t.Skip("jj not found")
	}
	if e.git, err = exec.LookPath("git"); err != nil {
		t.Skip("git not found")
	}
	e.env = append(exectest.VCSEnv(t), "PATH="+os.Getenv("PATH"))

	// An origin with one commit on main, and the project cloned from it.
	seed := filepath.Join(t.TempDir(), "seed")
	bare := filepath.Join(t.TempDir(), "origin.git")
	e.do(e.git, "", "init", seed)
	e.do(e.git, seed, "commit", "--allow-empty", "-m", "base")
	e.do(e.git, "", "clone", "--bare", seed, bare)
	e.project = filepath.Join(t.TempDir(), "r")
	if jjProject {
		e.do(e.jj, "", "git", "clone", "--colocate", bare, e.project)
	} else {
		e.do(e.git, "", "clone", bare, e.project)
	}
	e.g = &gatherer{Reconciler: Reconciler{
		JJ: Command("jj", hosttools.Program(e.jj, e.env)), Git: Command("git", hosttools.Program(e.git, e.env)),
		Projects: config.Projects{Repos: map[string]config.Project{"o/r": {Path: e.project}}},
	}}
	e.origin = bare
	return e
}

// do runs bin with args in dir, failing the test on error, and returns its output.
func (e *cloneEnv) do(bin, dir string, args ...string) string {
	e.t.Helper()
	cmd := exec.CommandContext(e.t.Context(), bin, args...)
	cmd.Dir, cmd.Env = dir, e.env
	out, err := cmd.CombinedOutput()
	if err != nil {
		e.t.Fatalf("%s %v: %v\n%s", filepath.Base(bin), args, err, out)
	}
	return string(out)
}

// clone makes the checkout o/r/<name> under the workspace root: a clone with its own store, as
// dispatch's is, of the origin, jj's colocated or git's.
func (e *cloneEnv) clone(name string, jjClone bool) string {
	e.t.Helper()
	ws := filepath.Join(e.root, "o", "r", name)
	if err := os.MkdirAll(filepath.Dir(ws), 0o755); err != nil {
		e.t.Fatal(err)
	}
	if jjClone {
		e.do(e.jj, "", "git", "clone", "--colocate", e.origin, ws)
	} else {
		e.do(e.git, "", "clone", e.origin, ws)
		e.do(e.git, ws, "switch", "-c", name)
	}
	return ws
}

func (e *cloneEnv) write(path, body string) {
	e.t.Helper()
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		e.t.Fatal(err)
	}
}

// A jj clone's bookmarked commits reach the project before the clone is deleted, are abandoned
// there (hidden, to be had by id), and the run's
// qm/<name>/... bookmarks are removed with it (another live run's are kept); no workspace is
// forgotten, no remote is left behind, and a bookmark the worker gave a name the project has
// leaves the project's own as it was. What the worker did not bookmark goes with the directory.
func TestRemoveCloneFetchesJJ(t *testing.T) {
	t.Parallel()
	e := newCloneEnv(t, true)
	jjp := func(args ...string) string {
		return e.do(e.jj, "", append([]string{"-R", e.project, "--ignore-working-copy"}, args...)...)
	}
	// Earlier publish bookmarks for this run, and another live run's bookmarks.
	jjp("bookmark", "create", "qm/issue-1/prev", "-r", "main@origin")
	jjp("bookmark", "create", "qm/issue-2/issue-2", "-r", "main@origin")

	ws := e.clone("issue-1", true)
	e.write(filepath.Join(ws, "a.txt"), "a\n")
	e.do(e.jj, "", "-R", ws, "commit", "-m", "bookmarked")
	e.do(e.jj, "", "-R", ws, "bookmark", "create", "issue-1", "-r", "@-")
	e.do(e.jj, "", "-R", ws, "bookmark", "set", "main", "-r", "@-")
	cid := e.do(e.jj, "", "-R", ws, "log", "--no-graph", "-r", "issue-1", "-T", "commit_id")
	e.write(filepath.Join(ws, "b.txt"), "b\n")
	e.do(e.jj, "", "-R", ws, "commit", "-m", "unbookmarked")
	before := jjp("workspace", "list")
	mainBefore := jjp("bookmark", "list", "main")

	if reason := e.g.removeCheckout(t.Context(), ws); reason != "" {
		t.Fatalf("kept: %s", reason)
	}
	if _, err := os.Lstat(ws); err == nil {
		t.Error("the clone is still there")
	}
	if got := jjp("workspace", "list"); got != before {
		t.Errorf("workspaces:\n%s\nwere:\n%s", got, before)
	}
	if got := jjp("git", "remote", "list"); strings.Contains(got, "qm-") {
		t.Errorf("a remote is left:\n%s", got)
	}
	if got := jjp("bookmark", "list", "main"); got != mainBefore {
		t.Errorf("the project's main changed:\n%s\nwas:\n%s", got, mainBefore)
	}
	log := jjp("log", "-r", "all()", "--no-graph", "-T", `description.first_line() ++ "|" ++ bookmarks ++ "\n"`)
	if strings.Contains(log, "bookmarked|") {
		t.Errorf("a commit of the run is visible:\n%s", log)
	}
	if got := jjp("log", "--no-graph", "-r", cid, "-T", "description"); got != "bookmarked\n" {
		t.Errorf("the fetched commit %s is %q", cid, got)
	}
	bms := jjp("bookmark", "list", "--all-remotes")
	if strings.Contains(bms, "qm/issue-1/") {
		t.Errorf("project still holds qm/issue-1/ bookmarks:\n%s", bms)
	}
	if !strings.Contains(bms, "qm/issue-2/issue-2:") {
		t.Errorf("another live run's bookmark was dropped:\n%s", bms)
	}
	if strings.Contains(bms, "\nissue-1:") || strings.HasPrefix(bms, "issue-1:") {
		t.Errorf("a worker's bookmark is a top-level one of the project:\n%s", bms)
	}
}

// The clone is the worker's: its git config names an fsmonitor command, and its jj repo config
// signs with a program. Removing it runs neither, whatever the project.
func TestRemoveCloneRunsNothingOfTheClone(t *testing.T) {
	t.Parallel()
	for _, jjProject := range []bool{true, false} {
		name := "git"
		if jjProject {
			name = "jj"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newCloneEnv(t, jjProject)
			ws := e.clone("issue-1", jjProject)
			marker := filepath.Join(t.TempDir(), "ran")
			hook := filepath.Join(t.TempDir(), "hook.sh")
			e.write(hook, "#!/bin/sh\ntouch "+marker+"\nexit 1\n")
			if err := os.Chmod(hook, 0o755); err != nil {
				t.Fatal(err)
			}
			cfg, err := os.OpenFile(filepath.Join(ws, ".git", "config"), os.O_APPEND|os.O_WRONLY, 0)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := cfg.WriteString("[core]\n\tfsmonitor = " + hook + "\n"); err != nil {
				t.Fatal(err)
			}
			if err := cfg.Close(); err != nil {
				t.Fatal(err)
			}
			if jjProject {
				e.write(filepath.Join(ws, ".jj", "repo", "config.toml"),
					"[signing]\nbehavior = \"force\"\nbackend = \"ssh\"\n[signing.backends.ssh]\nprogram = \""+hook+"\"\n")
			}
			if reason := e.g.removeCheckout(t.Context(), ws); reason != "" {
				t.Fatalf("kept: %s", reason)
			}
			if _, err := os.Lstat(marker); err == nil {
				t.Error("a command of the clone's config ran")
			}
			if _, err := os.Lstat(ws); err == nil {
				t.Error("the clone is still there")
			}
		})
	}
}

// A fetch that fails keeps the clone, whatever it holds, with the reason, for the next refresh;
// the retry then removes it.
func TestRemoveCloneFetchFailsJJ(t *testing.T) {
	t.Parallel()
	e := newCloneEnv(t, true)
	ws := e.clone("issue-1", true)
	e.write(filepath.Join(ws, "a.txt"), "a\n")
	e.do(e.jj, "", "-R", ws, "commit", "-m", "work")
	fail := true
	real := e.g.JJ
	e.g.JJ = func(ctx context.Context, args ...string) ([]byte, error) {
		if fail && slices.Contains(args, "fetch") {
			return nil, errors.New("network down")
		}
		return real(ctx, args...)
	}
	reason := e.g.removeCheckout(t.Context(), ws)
	if !strings.Contains(reason, "network down") || !strings.Contains(reason, "retried next refresh") {
		t.Errorf("reason %q", reason)
	}
	if _, err := os.Lstat(ws); err != nil {
		t.Errorf("the clone is gone: %v", err)
	}
	if got := e.do(e.jj, "", "-R", e.project, "--ignore-working-copy", "git", "remote", "list"); strings.Contains(got, "qm-") {
		t.Errorf("a remote is left:\n%s", got)
	}
	fail = false
	if reason := e.g.removeCheckout(t.Context(), ws); reason != "" {
		t.Fatalf("retry kept it: %s", reason)
	}
	if _, err := os.Lstat(ws); err == nil {
		t.Error("the clone is still there after the retry")
	}
}

// A git clone's branches are fetched into the project's store before it is deleted, and the
// run's qm/<name>/... branches are removed with it while another live run's are kept.
func TestRemoveCloneGit(t *testing.T) {
	t.Parallel()
	e := newCloneEnv(t, false)
	e.do(e.git, e.project, "branch", "qm/issue-1/prev", "HEAD")
	e.do(e.git, e.project, "branch", "qm/issue-2/issue-2", "HEAD")
	ws := e.clone("issue-1", false)
	e.write(filepath.Join(ws, "a.txt"), "a\n")
	e.do(e.git, ws, "add", ".")
	e.do(e.git, ws, "commit", "-m", "work")
	cid := strings.TrimSpace(e.do(e.git, ws, "rev-parse", "HEAD"))
	if reason := e.g.removeCheckout(t.Context(), ws); reason != "" {
		t.Fatalf("kept: %s", reason)
	}
	if _, err := os.Lstat(ws); err == nil {
		t.Error("the clone is still there")
	}
	if got := e.do(e.git, "", "-C", e.project, "log", "-1", "--format=%s", cid); strings.TrimSpace(got) != "work" {
		t.Errorf("fetched commit %s is %q, want work", cid, got)
	}
	refs := e.do(e.git, "", "-C", e.project, "for-each-ref")
	if strings.Contains(refs, "refs/heads/qm/issue-1/") {
		t.Errorf("project still holds qm/issue-1/ refs:\n%s", refs)
	}
	if !strings.Contains(refs, "refs/heads/qm/issue-2/issue-2") {
		t.Errorf("another live run's ref was dropped:\n%s", refs)
	}
}

// Fetch-back never copies a bookmark whose name starts with qm/, so two runs in a row never
// produce nested qm/.../qm/... bookmarks in either a jj or a git project.
func TestFetchBackSkipsQMBookmarks(t *testing.T) {
	t.Parallel()
	t.Run("jj", func(t *testing.T) {
		t.Parallel()
		e := newCloneEnv(t, true)
		jjp := func(args ...string) string {
			return e.do(e.jj, "", append([]string{"-R", e.project, "--ignore-working-copy"}, args...)...)
		}
		ws1 := e.clone("issue-1", true)
		e.write(filepath.Join(ws1, "a.txt"), "a\n")
		e.do(e.jj, "", "-R", ws1, "commit", "-m", "one")
		e.do(e.jj, "", "-R", ws1, "bookmark", "create", "feat-1", "-r", "@-")
		e.do(e.jj, "", "-R", ws1, "bookmark", "create", "qm/old/main", "-r", "main@origin")
		if err := e.g.deps().JJFetch(t.Context(), e.project, ws1, "issue-1"); err != nil {
			t.Fatal(err)
		}

		// Second run whose clone carries a qm/... bookmark too.
		ws2 := e.clone("issue-2", true)
		e.write(filepath.Join(ws2, "b.txt"), "b\n")
		e.do(e.jj, "", "-R", ws2, "commit", "-m", "two")
		e.do(e.jj, "", "-R", ws2, "bookmark", "create", "feat-2", "-r", "@-")
		e.do(e.jj, "", "-R", ws2, "bookmark", "create", "qm/issue-1/feat-1", "-r", "main@origin")
		if err := e.g.deps().JJFetch(t.Context(), e.project, ws2, "issue-2"); err != nil {
			t.Fatal(err)
		}

		bms := jjp("bookmark", "list", "-T", `if(!remote, name ++ "\n")`)
		for _, want := range []string{"qm/issue-1/feat-1", "qm/issue-2/feat-2"} {
			if !strings.Contains(bms, want) {
				t.Errorf("project lacks %q:\n%s", want, bms)
			}
		}
		for _, line := range strings.Split(bms, "\n") {
			if strings.Count(line, "qm/") > 1 {
				t.Errorf("nested qm/ bookmark created: %q\nfull list:\n%s", line, bms)
			}
		}
	})

	t.Run("git", func(t *testing.T) {
		t.Parallel()
		e := newCloneEnv(t, false)
		e.g.Run.PublisherDir = t.TempDir()
		ws1 := e.clone("issue-1", false)
		e.write(filepath.Join(ws1, "a.txt"), "a\n")
		e.do(e.git, ws1, "add", ".")
		e.do(e.git, ws1, "commit", "-m", "one")
		e.do(e.git, ws1, "branch", "qm/old/main", "HEAD")

		pub, err := e.g.deps().PublisherRepo(t.Context(), "o/r", e.project)
		if err != nil {
			t.Fatal(err)
		}
		if err := e.g.deps().FetchRun(t.Context(), e.project, pub, ws1, "issue-1"); err != nil {
			t.Fatal(err)
		}
		refs := e.do(e.git, "", "-C", e.project, "for-each-ref", "--format=%(refname)", "refs/heads/")
		if !strings.Contains(refs, "refs/heads/qm/issue-1/issue-1") {
			t.Errorf("project lacks qm/issue-1/issue-1:\n%s", refs)
		}
		for _, line := range strings.Split(refs, "\n") {
			if strings.Count(line, "qm/") > 1 {
				t.Errorf("nested qm/ git ref created: %q", line)
			}
		}
		bms := e.do(e.jj, "", "-R", pub, "--ignore-working-copy", "bookmark", "list", "-T", `if(!remote, name ++ "\n")`)
		if !strings.Contains(bms, "qm/issue-1/issue-1") {
			t.Errorf("publisher repo lacks qm/issue-1/issue-1:\n%s", bms)
		}
		for _, line := range strings.Split(bms, "\n") {
			if strings.Count(line, "qm/") > 1 {
				t.Errorf("nested qm/ publisher bookmark created: %q", line)
			}
		}

		// Removing the checkout also removes qm/issue-1/... from both project and publisher repo.
		if reason := e.g.removeCheckout(t.Context(), ws1); reason != "" {
			t.Fatalf("kept: %s", reason)
		}
		if got := e.do(e.git, "", "-C", e.project, "for-each-ref", "refs/heads/qm/issue-1/"); got != "" {
			t.Errorf("project still holds qm/issue-1/ refs:\n%s", got)
		}
		if got := e.do(e.jj, "", "-R", pub, "--ignore-working-copy", "bookmark", "list", "glob:qm/issue-1/*"); got != "" {
			t.Errorf("publisher repo still holds qm/issue-1/ bookmarks:\n%s", got)
		}
	})
}

// A jj workspace of the project, a sandboxed run's with sandbox_checkout = "workspace" too, is no
// clone: it is forgotten and removed with no fetch, as its commits are in the project's store.
func TestRemoveWorkspaceIsNoClone(t *testing.T) {
	t.Parallel()
	e := newCloneEnv(t, true)
	ws := filepath.Join(e.root, "o", "r", "issue-2")
	if err := os.MkdirAll(filepath.Dir(ws), 0o755); err != nil {
		t.Fatal(err)
	}
	e.do(e.jj, "", "-R", e.project, "workspace", "add", "--name", "issue-2", ws)
	e.write(filepath.Join(ws, "work.txt"), "w\n")
	e.do(e.jj, "", "-R", ws, "commit", "-m", "work")
	e.do(e.jj, "", "-R", ws, "bookmark", "create", "issue-2", "-r", "@-")
	if reason := e.g.removeCheckout(t.Context(), ws); reason != "" {
		t.Fatalf("kept: %s", reason)
	}
	if got := e.do(e.jj, "", "-R", e.project, "--ignore-working-copy", "workspace", "list"); strings.Contains(got, "issue-2") {
		t.Errorf("the workspace is not forgotten:\n%s", got)
	}
	got := e.do(e.jj, "", "-R", e.project, "--ignore-working-copy", "bookmark", "list", "--all-remotes")
	if strings.Contains(got, "qm/") || strings.Contains(got, "qm-") || !strings.Contains(got, "issue-2:") {
		t.Errorf("bookmarks after the removal, want issue-2 as it was and nothing fetched:\n%s", got)
	}
}

// A fetch that fails is a skipped item of a full refresh, with the reason, and the clone stays.
func TestRefreshSkipsFailedCloneFetch(t *testing.T) {
	t.Parallel()
	e := newCloneEnv(t, true)
	ws := e.clone("issue-1", true)
	e.write(filepath.Join(ws, "a.txt"), "a\n")
	e.do(e.jj, "", "-R", ws, "commit", "-m", "work")
	e.g.JJ = func(ctx context.Context, args ...string) ([]byte, error) {
		if slices.Contains(args, "fetch") {
			return nil, errors.New("network down")
		}
		return Command("jj", hosttools.Program(e.jj, e.env))(ctx, args...)
	}
	v := newVault(t)
	v.add("i1", "state: DONE\nkind: issue\nref: o/r#1\nws: "+ws+"\nclosed: 2026-10-01\n")
	rec := e.g.Reconciler
	rec.Tracker = tracker.NewGitHub((&fake{t: t, keyOf: ghKey(t)}).run)
	rec.Rex = rextest.New(t).Client()
	_, skipped := v.run(rec)
	var got string
	for _, s := range skipped {
		if s.Item == "i1" {
			got = s.Reason
		}
	}
	if !strings.Contains(got, "network down") || !strings.Contains(got, "retried next refresh") {
		t.Errorf("skipped %q", got)
	}
	if _, err := os.Lstat(ws); err != nil {
		t.Errorf("the clone is gone: %v", err)
	}
	if r := v.get("i1"); r.WS != ws {
		t.Errorf("ws dropped: %+v", r)
	}
}

// Refresh removes qm/... bookmarks left by an earlier version (including nested ones) the first
// time it meets a project with no live run of that name, while keeping a live run's own bookmarks.
func TestRefreshSweepsStaleQMBookmarks(t *testing.T) {
	t.Parallel()
	t.Run("jj", func(t *testing.T) {
		t.Parallel()
		e := newCloneEnv(t, true)
		jjp := func(args ...string) string {
			return e.do(e.jj, "", append([]string{"-R", e.project, "--ignore-working-copy"}, args...)...)
		}
		for _, bm := range []string{
			"qm/issue-479/main",
			"qm/orphan/feat",
			"qm/issue-485/qm/issue-468/qm/issue-477/main",
			"qm/live-1/live-1",
			"qm/live-1/qm/old/main",
		} {
			jjp("bookmark", "create", bm, "-r", "main@origin")
		}
		liveWS := filepath.Join(e.root, "o", "r", "live-1")
		v := newVault(t)
		v.add("r-479", "state: DONE\nkind: issue\nrepo: o/r\nref: o/r#479\nclosed: 2026-10-01\n")
		v.add("r-live", "state: IN_REVIEW\nkind: issue\nrepo: o/r\nref: o/r#2\nws: "+liveWS+"\n")
		rec := e.g.Reconciler
		rec.Tracker = tracker.NewGitHub((&fake{t: t, keyOf: ghKey(t), replies: map[string]reply{"o/r#2": {out: issue("OPEN", "", "")}}}).run)
		rec.Rex = rextest.New(t).Client()

		v.run(rec)

		bms := jjp("bookmark", "list", "-T", `if(!remote, name ++ "\n")`)
		for _, gone := range []string{
			"qm/issue-479/main",
			"qm/orphan/feat",
			"qm/issue-485/qm/issue-468/qm/issue-477/main",
			"qm/live-1/qm/old/main",
		} {
			if strings.Contains(bms, gone) {
				t.Errorf("stale bookmark %q was not removed:\n%s", gone, bms)
			}
		}
		for _, keep := range []string{"main", "qm/live-1/live-1"} {
			if !strings.Contains(bms, keep) {
				t.Errorf("bookmark %q was wrongly removed:\n%s", keep, bms)
			}
		}
	})

	t.Run("git", func(t *testing.T) {
		t.Parallel()
		e := newCloneEnv(t, false)
		for _, br := range []string{
			"qm/issue-479/main",
			"qm/issue-485/qm/issue-468/main",
			"qm/live-1/live-1",
			"qm/live-1/qm/old/main",
		} {
			e.do(e.git, e.project, "branch", br, "HEAD")
		}
		liveWS := filepath.Join(e.root, "o", "r", "live-1")
		v := newVault(t)
		v.add("r-live", "state: IN_REVIEW\nkind: issue\nrepo: o/r\nref: o/r#2\nws: "+liveWS+"\n")
		rec := e.g.Reconciler
		rec.Tracker = tracker.NewGitHub((&fake{t: t, keyOf: ghKey(t), replies: map[string]reply{"o/r#2": {out: issue("OPEN", "", "")}}}).run)
		rec.Rex = rextest.New(t).Client()

		v.run(rec)

		refs := e.do(e.git, "", "-C", e.project, "for-each-ref", "--format=%(refname)", "refs/heads/")
		for _, gone := range []string{
			"refs/heads/qm/issue-479/main",
			"refs/heads/qm/issue-485/qm/issue-468/main",
			"refs/heads/qm/live-1/qm/old/main",
		} {
			if strings.Contains(refs, gone) {
				t.Errorf("stale ref %q was not removed:\n%s", gone, refs)
			}
		}
		for _, keep := range []string{"refs/heads/main", "refs/heads/qm/live-1/live-1"} {
			if !strings.Contains(refs, keep) {
				t.Errorf("ref %q was wrongly removed:\n%s", keep, refs)
			}
		}
	})

	t.Run("project via projects.root", func(t *testing.T) {
		t.Parallel()
		e := newCloneEnv(t, true)
		projRoot := t.TempDir()
		dst := filepath.Join(projRoot, "o", "r")
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(e.project, dst); err != nil {
			t.Fatal(err)
		}
		e.do(e.jj, "", "-R", dst, "--ignore-working-copy", "bookmark", "create", "qm/old/main", "-r", "main@origin")
		v := newVault(t)
		v.add("r-1", "state: DONE\nkind: issue\nrepo: o/r\nref: o/r#1\nclosed: 2026-10-01\n")
		rec := e.g.Reconciler
		rec.Projects = config.Projects{Root: projRoot}
		rec.Tracker = tracker.NewGitHub((&fake{t: t, keyOf: ghKey(t)}).run)
		rec.Rex = rextest.New(t).Client()

		v.run(rec)

		bms := e.do(e.jj, "", "-R", dst, "--ignore-working-copy", "bookmark", "list", "-T", `if(!remote, name ++ "\n")`)
		if strings.Contains(bms, "qm/old/main") {
			t.Errorf("stale bookmark was not removed:\n%s", bms)
		}
	})
}
