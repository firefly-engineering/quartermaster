package dispatch

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/hosttools"
)

// fetching has f fetch trunk, from bare, the origin that withOrigin gave project.
func (f *fixture) fetching(t *testing.T, project, repo string) {
	t.Helper()
	f.d.Config.Dispatch.FetchTrunk = true
	url := "https://github.com/" + repo + ".git" // the form withOrigin sends to the bare repository
	if IsJJ(project) {
		f.run(t, f.jjBin, "-R", project, "git", "remote", "set-url", "origin", url)
		return
	}
	f.run(t, f.gitBin, "-C", project, "remote", "set-url", "origin", url)
	f.run(t, f.gitBin, "-C", project, "symbolic-ref", "refs/remotes/origin/HEAD", "refs/remotes/origin/main")
	f.run(t, f.gitBin, "-C", project, "update-ref", "refs/remotes/origin/main", "HEAD")
}

// merge adds a commit with file to main of the origin bare, and a branch of another name there, and returns
// main's new head.
func (f *fixture) merge(t *testing.T, bare, file, body string) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "merge")
	f.run(t, f.gitBin, "clone", "-q", "-b", "main", bare, dir)
	write(t, filepath.Join(dir, file), body)
	f.run(t, f.gitBin, "-C", dir, "add", file)
	f.run(t, f.gitBin, "-C", dir, "commit", "-q", "-m", "merge "+file)
	f.run(t, f.gitBin, "-C", dir, "push", "-q", "origin", "HEAD:main", "HEAD:refs/heads/other")
	return strings.TrimSpace(f.run(t, f.gitBin, "-C", dir, "rev-parse", "HEAD"))
}

// at is the commit the checkout ws starts on.
func (f *fixture) at(t *testing.T, ws string) string {
	t.Helper()
	if IsJJ(ws) {
		return f.run(t, f.jjBin, "-R", ws, "--ignore-working-copy", "log", "--no-graph", "-r", "@-", "-T", "commit_id")
	}
	return strings.TrimSpace(f.run(t, f.gitBin, "-C", ws, "rev-parse", "HEAD"))
}

// With fetch_trunk, a dispatch after a merge on origin starts from the new head, in each kind of checkout,
// and only the default branch is fetched; without, it starts where it always did and nothing is fetched.
func TestFreshFetchesTrunk(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		repo, ref string
		sandboxed bool
	}{
		"jj clone":     {"o/r", "o/r#11", true},
		"jj workspace": {"o/r", "o/r#11", false},
		"git worktree": {"o/g", "o/g#5", false},
	} {
		for _, on := range []bool{true, false} {
			t.Run(name+map[bool]string{true: ", on", false: ", off"}[on], func(t *testing.T) {
				t.Parallel()
				f := newFixture(t)
				project, bare := f.jjRepo, ""
				if c.repo == "o/g" {
					project = f.gitRepo
					bare = f.withOrigin(t, project, c.repo)
				} else {
					f.sandboxed(t)
					bare = f.bare
					if !c.sandboxed {
						h := f.d.Config.Harness["glm"]
						h.Sandbox = ""
						f.d.Config.Harness["glm"] = h
					}
				}
				f.fetching(t, project, c.repo)
				f.d.Config.Dispatch.FetchTrunk = on
				if !on {
					f.d.Host.Git = refuse(t, f.d.Host.Git, "fetch origin", "ls-remote")
					f.d.Host.JJ = refuse(t, f.d.Host.JJ, "git fetch")
				}
				before, stood := f.at(t, project), f.stands(t, project)
				head := f.merge(t, bare, "merged.txt", "m\n")

				res, err := f.d.Dispatch(t.Context(), date, ref(t, c.ref), Fresh, "")
				if err != nil {
					t.Fatal(err)
				}
				want := before
				if on {
					want = head
				}
				if got := f.at(t, res.Workspace); got != want {
					t.Errorf("the run starts at %s, want %s", got, want)
				}
				if len(res.Warnings) > 0 {
					t.Errorf("warnings %q", res.Warnings)
				}
				if got := f.stands(t, project); got != stood {
					t.Errorf("the working copy moved from %s to %s", stood, got)
				}
				if store, err := f.d.gitDir(t.Context(), project, IsJJ(project)); err != nil {
					t.Fatal(err)
				} else if refs := f.run(t, f.gitBin, "--git-dir", store, "for-each-ref"); strings.Contains(refs, "other") {
					t.Errorf("another branch was fetched:\n%s", refs)
				}
			})
		}
	}
}

// stands is the working copy of project: jj's commit, or git's branch and commit.
func (f *fixture) stands(t *testing.T, project string) string {
	t.Helper()
	if IsJJ(project) {
		return f.run(t, f.jjBin, "-R", project, "--ignore-working-copy", "log", "--no-graph", "-r", "default@", "-T", "commit_id")
	}
	return f.run(t, f.gitBin, "-C", project, "status", "--porcelain=2", "--branch")
}

// refuse is x, failing the test when it is run with one of the lines of arguments.
func refuse(t *testing.T, x hosttools.Exec, lines ...string) hosttools.Exec {
	return func(ctx context.Context, dir string, args ...string) ([]byte, error) {
		for _, l := range lines {
			if strings.Contains(strings.Join(args, " "), l) {
				t.Errorf("ran with %q", args)
			}
		}
		return x(ctx, dir, args...)
	}
}

// A fetch that fails or hangs is a warning naming the project, and the run starts from trunk as last fetched.
// So is one of a branch origin no longer has, which jj alone would take for a trunk deleted.
func TestFreshTrunkUnfetched(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		spoil func(t *testing.T, f *fixture)
		want  string
	}{
		"origin gone": {func(t *testing.T, f *fixture) {
			if err := os.Rename(f.bare, f.bare+".gone"); err != nil {
				t.Fatal(err)
			}
		}, "ls-remote"},
		"branch gone": {func(t *testing.T, f *fixture) {
			f.run(t, f.gitBin, "-C", f.bare, "branch", "-m", "main", "trunk")
		}, "origin has no branch main"},
		"hangs": {func(_ *testing.T, f *fixture) {
			git := f.d.Host.Git
			f.d.wait = 3 * time.Second
			f.d.Host.Git = func(ctx context.Context, dir string, args ...string) ([]byte, error) {
				if slices.Contains(args, "ls-remote") {
					<-ctx.Done()
					return nil, ctx.Err()
				}
				return git(ctx, dir, args...)
			}
		}, "took longer than 3s"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			f.sandboxed(t)
			f.fetching(t, f.jjRepo, "o/r")
			trunk := f.at(t, f.jjRepo)
			c.spoil(t, f)
			res, err := f.d.Dispatch(t.Context(), date, ref(t, "o/r#11"), Fresh, "")
			if err != nil {
				t.Fatal(err)
			}
			if len(res.Warnings) != 1 || !strings.HasPrefix(res.Warnings[0], "o/r: its trunk is as last fetched: ") || !strings.Contains(res.Warnings[0], c.want) {
				t.Errorf("warnings %q, want one with %q", res.Warnings, c.want)
			}
			if got := f.at(t, res.Workspace); got != trunk {
				t.Errorf("the run starts at %s, want %s", got, trunk)
			}
		})
	}
}

// A trunk rewritten on origin is taken, and the developer's own work on the old one stays where it is.
func TestFetchTrunkRewritten(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.sandboxed(t)
	f.fetching(t, f.jjRepo, "o/r")
	stood := f.stands(t, f.jjRepo)
	dir := filepath.Join(t.TempDir(), "rewrite")
	f.run(t, f.gitBin, "clone", "-q", f.bare, dir)
	f.run(t, f.gitBin, "-C", dir, "commit", "-q", "--amend", "-m", "rewritten")
	f.run(t, f.gitBin, "-C", dir, "push", "-q", "--force", "origin", "HEAD:main")
	head := strings.TrimSpace(f.run(t, f.gitBin, "-C", dir, "rev-parse", "HEAD"))
	if why := FetchTrunk(t.Context(), f.d.Config, f.d.Host, "o/r", 0); why != "" {
		t.Fatal(why)
	}
	if got := f.run(t, f.jjBin, "-R", f.jjRepo, "--ignore-working-copy", "log", "--no-graph", "-r", "main@origin", "-T", "commit_id"); got != head {
		t.Errorf("trunk is %s, want %s", got, head)
	}
	if got := f.stands(t, f.jjRepo); got != stood {
		t.Errorf("the working copy was rebased from %s to %s", stood, got)
	}
}

// A branch that moves on origin between the question and the fetch is fetched where it went, with no warning.
func TestFetchTrunkMovesMeanwhile(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.sandboxed(t)
	f.fetching(t, f.jjRepo, "o/r")
	f.merge(t, f.bare, "first.txt", "1\n")
	jj, head := f.d.Host.JJ, ""
	f.d.Host.JJ = func(ctx context.Context, dir string, args ...string) ([]byte, error) {
		if strings.Contains(strings.Join(args, " "), "git fetch") {
			head = f.merge(t, f.bare, "second.txt", "2\n")
		}
		return jj(ctx, dir, args...)
	}
	if why := FetchTrunk(t.Context(), f.d.Config, f.d.Host, "o/r", 0); why != "" {
		t.Error(why)
	}
	if got, err := f.d.trunk(t.Context(), f.jjRepo, true); err != nil || head == "" || got != head {
		t.Errorf("trunk is %s, %v, want %s", got, err, head)
	}
}

// A git checkout with no origin/HEAD is told how to get one, in one line, and what it says works.
func TestFetchTrunkNoOriginHead(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	bare := f.withOrigin(t, f.gitRepo, "o/g")
	f.fetching(t, f.gitRepo, "o/g")
	f.run(t, f.gitBin, "-C", f.gitRepo, "symbolic-ref", "--delete", "refs/remotes/origin/HEAD")
	head := f.merge(t, bare, "merged.txt", "m\n")
	why := FetchTrunk(t.Context(), f.d.Config, f.d.Host, "o/g", 0)
	if !strings.Contains(why, "`git remote set-head origin --auto` in "+f.gitRepo) || strings.Contains(why, "\n") {
		t.Errorf("warning %q", why)
	}
	for _, args := range [][]string{{"fetch", "origin"}, {"remote", "set-head", "origin", "--auto"}} {
		if _, err := f.d.Host.Git(t.Context(), f.gitRepo, append([]string{"-C", f.gitRepo}, args...)...); err != nil {
			t.Fatal(err)
		}
	}
	if why := FetchTrunk(t.Context(), f.d.Config, f.d.Host, "o/g", 0); why != "" {
		t.Error(why)
	}
	if got, err := f.d.trunk(t.Context(), f.gitRepo, false); err != nil || got != head {
		t.Errorf("trunk is %s, %v, want %s", got, err, head)
	}
}

// When the merge changed flake.lock, a dispatch into a vm does not use the old lock's template, and a
// preparation after such a merge makes the new one's.
func TestFreshFetchesTrunkForTemplate(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	g := f.inGuests(t)
	f.fetching(t, f.jjRepo, "o/r")
	f.merge(t, f.bare, "flake.lock", `{"new":1}`)
	fresh := func() error {
		_, err := f.d.Dispatch(t.Context(), date, ref(t, "o/r#11"), Fresh, "")
		return err
	}
	if err := fresh(); !isNotReady(err) {
		t.Fatalf("err %v, want the new lock's template missing", err)
	}
	f.merge(t, f.bare, "flake.lock", `{"new":2}`)
	if why := FetchTrunk(t.Context(), f.d.Config, f.d.Host, "o/r", 0); why != "" {
		t.Fatal(why)
	}
	if err := g.vm.Build(t.Context(), "o/r", func(string) {}); err != nil {
		t.Fatal(err)
	}
	if err := fresh(); err != nil {
		t.Errorf("with the template of the merged lock: %v", err)
	}
}

// A clone of a git project is made at the fetched trunk.
func TestFetchTrunkGitClone(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	bare := f.withOrigin(t, f.gitRepo, "o/g")
	f.fetching(t, f.gitRepo, "o/g")
	head := f.merge(t, bare, "merged.txt", "m\n")
	if why := FetchTrunk(t.Context(), f.d.Config, f.d.Host, "o/g", 0); why != "" {
		t.Fatal(why)
	}
	ws := filepath.Join(f.root, "o", "g", "issue-5")
	if _, err := f.d.workspace(t.Context(), "o/g", f.gitRepo, ws, "issue-5", config.CheckoutClone); err != nil {
		t.Fatal(err)
	}
	if got := f.at(t, ws); got != head {
		t.Errorf("the clone is at %s, want %s", got, head)
	}
}

// A merge of the very commit the developer stands on moves nothing under them, and asks no signing agent.
func TestFetchTrunkOfWorkingCopy(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.sandboxed(t)
	f.fetching(t, f.jjRepo, "o/r")
	f.run(t, f.jjBin, "-R", f.jjRepo, "describe", "-m", "mine")
	f.run(t, f.jjBin, "-R", f.jjRepo, "bookmark", "create", "mine", "-r", "@")
	f.run(t, f.jjBin, "-R", f.jjRepo, "git", "push", "--remote", "origin", "-b", "mine")
	head := f.stands(t, f.jjRepo)
	f.run(t, f.gitBin, "-C", f.bare, "update-ref", "refs/heads/main", "mine")
	f.run(t, f.jjBin, "-R", f.jjRepo, "config", "set", "--repo", "signing.behavior", "own")
	f.run(t, f.jjBin, "-R", f.jjRepo, "config", "set", "--repo", "signing.backend", "gpg")
	f.run(t, f.jjBin, "-R", f.jjRepo, "config", "set", "--repo", "signing.backends.gpg.program", "/nonexistent")
	if why := FetchTrunk(t.Context(), f.d.Config, f.d.Host, "o/r", 0); why != "" {
		t.Fatal(why)
	}
	if got := f.stands(t, f.jjRepo); got != head {
		t.Errorf("the working copy moved from %s to %s", head, got)
	}
	if got, err := f.d.trunk(t.Context(), f.jjRepo, true); err != nil || got != head {
		t.Errorf("trunk is %s, %v, want %s", got, err, head)
	}
}

// A trunk() that a fetch of origin would leave conflicted, or not move, is a warning, and stays.
func TestFetchTrunkElsewhere(t *testing.T) {
	t.Parallel()
	for name, tt := range map[string]struct{ set []string }{
		"unpushed commits": {[]string{"bookmark", "set", "main", "-r", "@"}},
		"untracked":        {[]string{"bookmark", "untrack", "main", "--remote", "origin"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			f.sandboxed(t)
			f.fetching(t, f.jjRepo, "o/r")
			f.d.Host = f.box.host // whose trunk() is the local main
			f.run(t, f.jjBin, "-R", f.jjRepo, "describe", "-m", "mine")
			f.run(t, f.jjBin, append([]string{"-R", f.jjRepo}, tt.set...)...)
			f.merge(t, f.bare, "merged.txt", "m\n")
			before, err := f.d.trunk(t.Context(), f.jjRepo, true)
			if err != nil {
				t.Fatal(err)
			}
			if why := FetchTrunk(t.Context(), f.d.Config, f.d.Host, "o/r", 0); !strings.Contains(why, "jj's trunk()") {
				t.Errorf("warning %q", why)
			}
			if now, err := f.d.trunk(t.Context(), f.jjRepo, true); err != nil || now != before {
				t.Errorf("trunk went from %s to %s, %v", before, now, err)
			}
		})
	}
}

// A dispatch refused after a fetch that failed says both.
func TestFreshRefusedUnfetched(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	env := f.inEnvironment(t)
	f.fetching(t, f.jjRepo, "o/r")
	if err := os.Rename(f.bare, f.bare+".gone"); err != nil {
		t.Fatal(err)
	}
	env.NotReady("o/r", "box")
	_, err := f.d.Dispatch(t.Context(), date, ref(t, "o/r#11"), Fresh, "")
	if !isNotReady(err) || !strings.Contains(err.Error(), "\nwarning: o/r: its trunk is as last fetched: ") {
		t.Errorf("err %v", err)
	}
}
