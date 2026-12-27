package sandbox

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/firefly-engineering/quartermaster/worklog/internal/hosttools"
)

// A workspace run shares the main checkout's store read-write, and that store holds files git
// and jj run programs from, on the developer's next command outside the boundary. The policy
// takes write back from each with a playpen exclusion (its spec §8.4), which only macOS has
// (playpen#127). Reads stay allowed.
//
// In a git directory:
//   - config: core.fsmonitor, core.hooksPath, core.pager, gpg.program, aliases, filter, diff and
//     merge drivers (git-config(1));
//   - config.worktree, of it and of each linked worktree: read as config is when
//     extensions.worktreeConfig is set (git-worktree(1), "Configuration file");
//   - hooks: run as they are (githooks(5));
//   - commondir, of it and of each linked worktree: names the directory config and hooks are
//     read from instead (gitrepository-layout(5));
//   - the same of each submodule's git directory under modules, which git status enters
//     (gitrepository-layout(5)).
//
// In jj's repository directory:
//   - config.toml: the repository config of a jj before 0.38, and one a later jj moves to the
//     developer's own config, and then applies, when config-id is gone (jj 0.46,
//     lib/src/secure_config.rs). config-id itself is left writable: the worker's jj writes it.
//   - store/git_target: names the git directory, whose config and hooks jj's git runs with
//     (jj 0.46, lib/src/git_backend.rs);
//   - store/git, the git directory of a repository that is not colocated.

// CheckShared refuses a workspace run on a platform whose playpen has no exclusions.
func (p Playpen) CheckShared() error {
	if system := p.system(); !strings.HasSuffix(system, "-darwin") {
		return fmt.Errorf("sandbox_checkout = \"workspace\" is not available on %s: the worker could write the config and hooks of the main checkout's store, which run outside the sandbox, and playpen can only keep them read-only on macOS (https://github.com/firefly-engineering/playpen/issues/127): use \"clone\"", system)
	}
	return nil
}

// system is the nix system a run is built for and runs on.
func (p Playpen) system() string {
	if p.System != "" {
		return p.System
	}
	return hostSystem()
}

// gitExclusions are the paths of the git directory dir a worker must not write.
func gitExclusions(dir string) []string {
	redirects := func(d string) []string {
		return []string{filepath.Join(d, "config.worktree"), filepath.Join(d, "commondir")}
	}
	out := append([]string{filepath.Join(dir, "config"), filepath.Join(dir, "hooks")}, redirects(dir)...)
	worktrees, _ := os.ReadDir(filepath.Join(dir, "worktrees")) // none when missing
	for _, w := range worktrees {
		if w.IsDir() {
			out = append(out, redirects(filepath.Join(dir, "worktrees", w.Name()))...)
		}
	}
	// A submodule's name may hold slashes, so its git directory, told by its HEAD, may be deeper.
	_ = filepath.WalkDir(filepath.Join(dir, "modules"), func(path string, d fs.DirEntry, err error) error {
		if err != nil || !d.IsDir() {
			return nil
		}
		if _, err := os.Stat(filepath.Join(path, "HEAD")); err != nil {
			return nil
		}
		out = append(out, gitExclusions(path)...)
		return filepath.SkipDir
	})
	return out
}

// jjExclusions are the paths of jj's repository directory dir a worker must not write.
func jjExclusions(dir string) []string {
	out := []string{filepath.Join(dir, "config.toml"), filepath.Join(dir, "store", "git_target")}
	if git := filepath.Join(dir, "store", "git"); isDir(git) {
		out = append(out, gitExclusions(git)...)
	}
	return out
}

func isDir(path string) bool {
	fi, err := os.Stat(path)
	return err == nil && fi.IsDir()
}

// protect makes each path r's policy excludes exist, outside the sandbox: playpen refuses a
// missing exclusion, and a worker could create the file later.
func (p Playpen) protect(ctx context.Context, r Run) error {
	// jj writes config-id, and moves a config.toml of the store to the developer's own config,
	// now, so that no later jj finds one to move.
	if _, err := hosttools.Run(ctx, "jj", p.Host.JJ, r.Project, "-R", r.Project, "--ignore-working-copy", "config", "path", "--repo"); err != nil {
		return err
	}
	legacy := filepath.Join(r.Project, ".jj", "repo", "config.toml")
	for _, root := range r.roots() {
		for _, x := range root.Exclude {
			if err := ensure(x.Path, x.Path == legacy); err != nil {
				return fmt.Errorf("keeping %s read-only in the sandbox: %w", x.Path, err)
			}
		}
	}
	return nil
}

// ensure creates path when missing: hooks as a directory, commondir naming its own directory
// (git cannot read an empty one; with any, it ignores that directory's core.bare and
// core.worktree), and any other as an empty file. A symlink is refused, since the
// exclusion would cover its target and leave the link to be replaced; jj's own, which its move
// of config.toml leaves (jjLink), becomes a copy of its target.
func ensure(path string, jjLink bool) error {
	fi, err := os.Lstat(path)
	var content []byte
	switch {
	case errors.Is(err, fs.ErrNotExist):
		switch filepath.Base(path) {
		case "hooks":
			return os.Mkdir(path, 0o755)
		case "commondir":
			content = []byte(".\n")
		}
	case err != nil:
		return err
	case fi.Mode()&fs.ModeSymlink == 0:
		return nil
	case !jjLink:
		return errors.New("it is a symlink, which the worker could replace: make it a file or directory of its own")
	default:
		if content, err = os.ReadFile(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	return writeFile(path, content, 0o644)
}
