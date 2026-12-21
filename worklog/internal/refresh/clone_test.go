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

	"github.com/firefly-engineering/quartermaster/internal/rex/rextest"
	"github.com/firefly-engineering/quartermaster/internal/tracker"
	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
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
	home := t.TempDir()
	jjCfg, gitCfg := filepath.Join(home, "jj.toml"), filepath.Join(home, "gitconfig")
	for path, body := range map[string]string{
		jjCfg:  "[user]\nname = \"Test\"\nemail = \"test@example.com\"\n",
		gitCfg: "[user]\n\tname = Test\n\temail = test@example.com\n[init]\n\tdefaultBranch = main\n",
	} {
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	e.env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + home, "JJ_CONFIG=" + jjCfg, "GIT_CONFIG_GLOBAL=" + gitCfg, "GIT_CONFIG_NOSYSTEM=1"}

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
		JJ: Command("jj", e.jj, e.env), Git: Command("git", e.git, e.env),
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

// A jj clone's bookmarked commits reach the project under qm/<name>/, before the clone is
// deleted; no workspace is forgotten, no remote is left behind, and a bookmark the worker gave a
// name the project has is carried, not lost, and leaves the project's own as it was. What the
// worker did not bookmark goes with the directory.
func TestRemoveCloneFetchesJJ(t *testing.T) {
	t.Parallel()
	e := newCloneEnv(t, true)
	ws := e.clone("issue-1", true)
	e.write(filepath.Join(ws, "a.txt"), "a\n")
	e.do(e.jj, "", "-R", ws, "commit", "-m", "bookmarked")
	e.do(e.jj, "", "-R", ws, "bookmark", "create", "issue-1", "-r", "@-")
	e.do(e.jj, "", "-R", ws, "bookmark", "set", "main", "-r", "@-")
	e.write(filepath.Join(ws, "b.txt"), "b\n")
	e.do(e.jj, "", "-R", ws, "commit", "-m", "unbookmarked")
	before := e.do(e.jj, "", "-R", e.project, "--ignore-working-copy", "workspace", "list")
	mainBefore := e.do(e.jj, "", "-R", e.project, "--ignore-working-copy", "bookmark", "list", "main")

	if reason := e.g.removeCheckout(t.Context(), ws); reason != "" {
		t.Fatalf("kept: %s", reason)
	}
	if _, err := os.Lstat(ws); err == nil {
		t.Error("the clone is still there")
	}
	jjp := func(args ...string) string {
		return e.do(e.jj, "", append([]string{"-R", e.project, "--ignore-working-copy"}, args...)...)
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
	for _, want := range []string{"bookmarked|qm/issue-1/issue-1", "qm/issue-1/main"} {
		if !strings.Contains(log, want) {
			t.Errorf("project lacks %q:\n%s", want, log)
		}
	}
	if strings.Contains(log, "unbookmarked|qm") {
		t.Errorf("an unbookmarked commit is carried:\n%s", log)
	}
	if strings.Contains(log, " issue-1 ") || strings.Contains(log, "|issue-1 ") {
		t.Errorf("a worker's bookmark is a top-level one of the project:\n%s", log)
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

// A git clone's branches are fetched, namespaced by the checkout, before it is deleted.
func TestRemoveCloneGit(t *testing.T) {
	t.Parallel()
	e := newCloneEnv(t, false)
	ws := e.clone("issue-1", false)
	e.write(filepath.Join(ws, "a.txt"), "a\n")
	e.do(e.git, ws, "add", ".")
	e.do(e.git, ws, "commit", "-m", "work")
	if reason := e.g.removeCheckout(t.Context(), ws); reason != "" {
		t.Fatalf("kept: %s", reason)
	}
	if _, err := os.Lstat(ws); err == nil {
		t.Error("the clone is still there")
	}
	if got := e.do(e.git, "", "-C", e.project, "log", "-1", "--format=%s", "qm/issue-1/issue-1"); strings.TrimSpace(got) != "work" {
		t.Errorf("the branch's tip is %q", got)
	}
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
		return Command("jj", e.jj, e.env)(ctx, args...)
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
