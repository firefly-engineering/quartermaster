package sandbox

import (
	"bytes"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"

	"github.com/firefly-engineering/quartermaster/internal/exectest"
	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/environment"
	"github.com/firefly-engineering/quartermaster/worklog/internal/hosttools"
	"github.com/firefly-engineering/quartermaster/worklog/internal/publish"
)

// A file a stage left is handed over as bytes up to the cap. One over it, a symlink, even to a good
// file, one in a symlinked directory, a directory and a FIFO, which is not waited on, are each
// refused for what they are; one not there yet and one that cannot be read are neither.
func TestCollectFile(t *testing.T) {
	t.Parallel()
	const limit = 16
	good := []byte(strings.Repeat("x", limit))
	unread := errors.New("could not be read")
	for _, c := range []struct {
		name string
		make func(t *testing.T, file string) error
		want error
	}{
		{"at the cap", func(_ *testing.T, file string) error { return os.WriteFile(file, good, 0o644) }, nil},
		{"none", func(*testing.T, string) error { return nil }, fs.ErrNotExist},
		{"no directory", func(_ *testing.T, file string) error { return os.Remove(filepath.Dir(file)) }, fs.ErrNotExist},
		{"over the cap", func(_ *testing.T, file string) error { return os.WriteFile(file, append(good, 'x'), 0o644) }, environment.TooLarge},
		{"a symlink", func(t *testing.T, file string) error {
			secret := filepath.Join(t.TempDir(), "secret")
			return errors.Join(os.WriteFile(secret, good, 0o644), os.Symlink(secret, file))
		}, environment.Symlink},
		{"in a symlinked directory", func(t *testing.T, file string) error {
			dir := t.TempDir()
			return errors.Join(os.WriteFile(filepath.Join(dir, filepath.Base(file)), good, 0o644),
				os.Remove(filepath.Dir(file)), os.Symlink(dir, filepath.Dir(file)))
		}, environment.Symlink},
		{"a directory", func(_ *testing.T, file string) error { return os.Mkdir(file, 0o755) }, environment.NotRegular},
		{"a FIFO", func(_ *testing.T, file string) error { return syscall.Mkfifo(file, 0o644) }, environment.NotRegular},
		{"unreadable", func(_ *testing.T, file string) error { return os.WriteFile(file, good, 0) }, unread},
	} {
		for name, f := range map[string]environment.File{"report": environment.Report, "recommendations": environment.Recommendations} {
			t.Run(name+" "+c.name, func(t *testing.T) {
				t.Parallel()
				state, run := t.TempDir(), environment.Checkout{Repo: "o/r", Name: "issue-1", Path: t.TempDir()}
				file := filepath.Join(run.Path, publish.ReportFile)
				if f == environment.Recommendations {
					file = filepath.Join(ReviewDir(state, run.Repo, run.Name), publish.RecommendationsFile)
				}
				if err := errors.Join(os.MkdirAll(filepath.Dir(file), 0o755), c.make(t, file)); err != nil {
					t.Fatal(err)
				}
				got, err := New(config.Config{}, hosttools.Tools{}, Paths{Dir: state}).Collect(run).File(t.Context(), f, limit)
				if c.want == unread {
					if err == nil {
						t.Skip("this user reads any file")
					}
					if errors.Is(err, fs.ErrNotExist) || errors.As(err, new(environment.FileRefusal)) {
						t.Errorf("err %v, want neither absent nor refused", err)
					}
					return
				}
				if !errors.Is(err, c.want) || (err == nil) != bytes.Equal(got, good) {
					t.Errorf("got %q, %v, want %v", got, err, c.want)
				}
			})
		}
	}
}

// A file or its directory swapped, once checked, for a link out of the checkout has nothing outside
// read, and one swapped for a FIFO or a directory is refused and not waited on.
func TestReadInAfterASwap(t *testing.T) {
	t.Parallel()
	out := t.TempDir()
	secret := filepath.Join(out, filepath.Base(publish.ReportFile))
	writeT(t, secret, "secret")
	for _, c := range []struct {
		name string
		swap func(file string) error
		want error // nil for any
	}{
		{"the directory for a link out", func(file string) error {
			return errors.Join(os.Remove(filepath.Dir(file)), os.Symlink(out, filepath.Dir(file)))
		}, nil},
		{"the file for a link out", func(file string) error { return os.Symlink(secret, file) }, nil},
		{"the file for a FIFO", func(file string) error { return syscall.Mkfifo(file, 0o644) }, environment.NotRegular},
		{"the file for a directory", func(file string) error { return os.Mkdir(file, 0o755) }, environment.NotRegular},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			ws := t.TempDir()
			file := filepath.Join(ws, publish.ReportFile)
			root, err := os.OpenRoot(ws)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = root.Close() }()
			if err := errors.Join(os.Mkdir(filepath.Dir(file), 0o755), c.swap(file)); err != nil {
				t.Fatal(err)
			}
			if got, err := readIn(root, publish.ReportFile, 16); err == nil || len(got) != 0 || c.want != nil && !errors.Is(err, c.want) {
				t.Errorf("read %q, %v, want %v", got, err, c.want)
			}
		})
	}
}

// A clone's branches are listed and its commits fetched into another repository, and nothing of the
// clone's own config, the worker's, runs for it.
func TestCollectCommitsRunsNothingOfTheClone(t *testing.T) {
	t.Parallel()
	gitExe, env := onPath(t, "git"), exectest.VCSEnv(t)
	root := t.TempDir()
	ws, project, into := filepath.Join(root, "ws"), filepath.Join(root, "main"), filepath.Join(root, "into.git")
	marker, hook := filepath.Join(root, "ran"), filepath.Join(root, "hook.sh")
	if err := exectest.WriteScript(hook, "#!/bin/sh\ntouch "+marker+"\n"); err != nil {
		t.Fatal(err)
	}
	git := func(dir string, args ...string) string {
		t.Helper()
		return runTool(t, gitExe, dir, env, args...)
	}
	git(root, "init", "-q", ws)
	git(root, "init", "-q", project)
	git(root, "init", "-q", "--bare", into)
	git(ws, "commit", "-q", "--allow-empty", "-m", "x")
	git(ws, "branch", "feat")
	git(ws, "tag", "v1")
	git(ws, "config", "core.fsmonitor", hook)
	run := New(config.Config{Projects: config.Projects{Repos: map[string]config.Project{"o/r": {Path: project}}}},
		hosttools.Tools{Git: hosttools.Program(gitExe, env)}, Paths{}).Collect(environment.Checkout{Repo: "o/r", Name: "ws", Path: ws})

	if s, err := run.Store(t.Context()); err != nil || s != environment.Own {
		t.Errorf("store %v, %v", s, err)
	}
	if have, err := run.Branches(t.Context()); err != nil || !slices.Contains(have, "feat") || slices.Contains(have, "v1") {
		t.Errorf("branches %q, %v", have, err)
	}
	if err := run.Fetch(t.Context(), into, "+refs/heads/feat:refs/heads/qm/feat"); err != nil {
		t.Fatal(err)
	}
	if refs := git(into, "for-each-ref", "--format=%(refname)"); strings.TrimSpace(refs) != "refs/heads/qm/feat" {
		t.Errorf("fetched %q", refs)
	}
	if _, err := os.Lstat(marker); err == nil {
		t.Error("a command of the clone's config ran")
	}
}

// Whose store a run's commits are in: a workspace's or worktree's are in the project's, and there is
// nothing of a checkout that is gone. Without git, or the project's checkout, no branch is listed.
func TestCollectStore(t *testing.T) {
	t.Parallel()
	env := New(config.Config{}, hosttools.Tools{}, Paths{})
	workspace, worktree := t.TempDir(), t.TempDir()
	if err := os.Mkdir(filepath.Join(workspace, ".jj"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeT(t, filepath.Join(workspace, ".jj", "repo"), "/src/o/r/.jj/repo")
	writeT(t, filepath.Join(worktree, ".git"), "gitdir: /src/o/r/.git/worktrees/x\n")
	for path, want := range map[string]environment.Store{
		workspace: environment.Shared, worktree: environment.Shared, filepath.Join(worktree, "none"): environment.Gone,
	} {
		if got, err := env.Collect(environment.Checkout{Repo: "o/r", Path: path}).Store(t.Context()); err != nil || got != want {
			t.Errorf("%s: store %v, %v, want %v", path, got, err, want)
		}
	}
	if _, err := env.Collect(environment.Checkout{Repo: "o/r", Path: workspace}).Branches(t.Context()); err == nil {
		t.Error("branches listed without git")
	}
}
