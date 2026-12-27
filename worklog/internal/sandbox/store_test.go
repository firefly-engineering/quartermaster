package sandbox

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/firefly-engineering/quartermaster/worklog/internal/machine"
)

// A workspace run's preparation makes every excluded path of the main store exist, and a
// worker's ordinary jj work in the workspace writes none of them, with a real jj.
func TestProtectedStore(t *testing.T) {
	t.Parallel()
	for _, layout := range []string{"--colocate", "--no-colocate"} {
		t.Run(layout, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			p, env := prepareFixture(t, "Dev", "dev@example.com")
			project, ws := filepath.Join(t.TempDir(), "main"), filepath.Join(t.TempDir(), "issue-1")
			jj := func(env []string, dir string, args ...string) { runTool(t, onPath(t, "jj"), dir, env, args...) }
			jj(env, t.TempDir(), "git", "init", layout, project)
			jj(env, project, "describe", "-m", "trunk")
			jj(env, project, "workspace", "add", "--name", "issue-1", ws)
			// The repository config an older jj wrote, which this one moves and links to.
			legacy := filepath.Join(project, ".jj", "repo", "config.toml")
			if err := os.Remove(filepath.Join(project, ".jj", "repo", "config-id")); err != nil && !os.IsNotExist(err) {
				t.Fatal(err)
			}
			if err := os.WriteFile(legacy, []byte("[ui]\ncolor = \"never\"\n"), 0o644); err != nil {
				t.Fatal(err)
			}

			r := Run{Repo: "o/r", Project: project, Checkout: ws, Shared: true}
			if _, err := p.protect(ctx, r); err != nil {
				t.Fatal(err)
			}
			if b, err := os.ReadFile(legacy); err != nil || !strings.Contains(string(b), "never") {
				t.Errorf("config.toml %q, %v: want its content kept", b, err)
			}
			var excluded []string
			for _, root := range rootsOf(t, r) {
				for _, x := range root.Exclude {
					excluded = append(excluded, x.Path)
				}
			}
			before := snapshot(t, excluded)

			// The worker's jj has a home of its own, so it has never seen the repository.
			worker := append(slices.Clone(env), "HOME="+t.TempDir(), "XDG_CONFIG_HOME="+t.TempDir())
			if err := os.WriteFile(filepath.Join(ws, "work.txt"), []byte("w\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			for _, args := range [][]string{
				{"commit", "-m", "work"},
				{"describe", "-m", "more"},
				{"bookmark", "create", "issue-1", "-r", "@-"},
				{"new", "root()", "-m", "other"},
				{"rebase", "-r", "issue-1", "-o", "@"},
				{"log"},
			} {
				jj(worker, ws, args...)
			}

			if after := snapshot(t, excluded); after != before {
				t.Errorf("the worker's jj wrote an excluded path:\n%s\nwas:\n%s", after, before)
			}
			// The developer's jj and the preparation of the next run still work.
			jj(env, project, "log")
			if _, err := p.protect(ctx, r); err != nil {
				t.Error(err)
			}
		})
	}
}

// snapshot is the inode, time and content of everything at and under paths, none a symlink.
func snapshot(t *testing.T, paths []string) string {
	t.Helper()
	var b strings.Builder
	for _, path := range paths {
		if fi, err := os.Lstat(path); err != nil || fi.Mode()&fs.ModeSymlink != 0 {
			t.Fatalf("excluded %s: %v; want a file or directory", path, err)
		}
		err := filepath.WalkDir(path, func(f string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			fi, err := d.Info()
			if err != nil {
				return err
			}
			var content []byte
			if !d.IsDir() {
				if content, err = os.ReadFile(f); err != nil {
					return err
				}
			}
			b.WriteString(f + " " + strconv.FormatUint(uint64(fi.Sys().(*syscall.Stat_t).Ino), 10) + " " +
				fi.ModTime().String() + " " + strconv.Quote(string(content)) + "\n")
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	return b.String()
}

// A symlink where an exclusion goes would leave the link for the worker to replace.
func TestProtectSymlink(t *testing.T) {
	t.Parallel()
	link := filepath.Join(t.TempDir(), "hooks")
	if err := os.Symlink(t.TempDir(), link); err != nil {
		t.Fatal(err)
	}
	found, err := machine.Look(t.Context(), local(), link)
	if err != nil {
		t.Fatal(err)
	}
	if err := ensure(t.Context(), local(), link, found[0], false); err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Errorf("symlink: %v", err)
	}
}

// jj's link to a config that cannot be reached is refused, never taken for one that is gone, which
// would drop it.
func TestProtectUnreachable(t *testing.T) {
	t.Parallel()
	closed, link := filepath.Join(t.TempDir(), "closed"), filepath.Join(t.TempDir(), "config.toml")
	writeT(t, filepath.Join(closed, "sub", "config.toml"), "kept")
	if err := os.Symlink(filepath.Join(closed, "sub", "config.toml"), link); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(closed, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.Chmod(closed, 0o700); err != nil {
			t.Error(err)
		}
	})
	if _, err := os.Stat(link); err == nil {
		t.Skip("this user reads every file")
	}
	if found, err := machine.Look(t.Context(), local(), link); err == nil || !strings.Contains(err.Error(), "permission denied") {
		t.Errorf("found %+v, %v", found, err)
	}
}

func TestCheckShared(t *testing.T) {
	t.Parallel()
	if err := (Playpen{System: "aarch64-darwin"}).CheckShared(); err != nil {
		t.Error(err)
	}
	err := Playpen{System: "x86_64-linux"}.CheckShared()
	if err == nil || !strings.Contains(err.Error(), "macOS") {
		t.Errorf("linux: %v", err)
	}
}
