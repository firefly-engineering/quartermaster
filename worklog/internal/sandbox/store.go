package sandbox

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/firefly-engineering/quartermaster/internal/command"
	"github.com/firefly-engineering/quartermaster/worklog/internal/machine"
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

// gitExclusions are the paths of the git directory dir on m a worker must not write.
func gitExclusions(ctx context.Context, m machine.Machine, dir string) ([]string, error) {
	redirects := func(d string) []string {
		return []string{filepath.Join(d, "config.worktree"), filepath.Join(d, "commondir")}
	}
	out := append([]string{filepath.Join(dir, "config"), filepath.Join(dir, "hooks")}, redirects(dir)...)
	worktrees, err := machine.Dirs(ctx, m, filepath.Join(dir, "worktrees"))
	if err != nil {
		return nil, err
	}
	for _, w := range worktrees {
		out = append(out, redirects(filepath.Join(dir, "worktrees", w))...)
	}
	modules := filepath.Join(dir, "modules")
	found, err := machine.Look(ctx, m, modules)
	if err != nil || !found[0].Dir || found[0].Link {
		return out, err
	}
	inside, err := moduleExclusions(ctx, m, modules)
	return append(out, inside...), err
}

// moduleExclusions are gitExclusions of each submodule's git directory at or under dir on m. A
// submodule's name may hold slashes, so its git directory, told by its HEAD, may be deeper.
func moduleExclusions(ctx context.Context, m machine.Machine, dir string) ([]string, error) {
	head, err := machine.Look(ctx, m, filepath.Join(dir, "HEAD"))
	if err != nil {
		return nil, err
	}
	if head[0].Leads() {
		return gitExclusions(ctx, m, dir)
	}
	names, err := machine.Dirs(ctx, m, dir)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, name := range names {
		inside, err := moduleExclusions(ctx, m, filepath.Join(dir, name))
		if err != nil {
			return nil, err
		}
		out = append(out, inside...)
	}
	return out, nil
}

// jjExclusions are the paths of jj's repository directory dir on m a worker must not write.
func jjExclusions(ctx context.Context, m machine.Machine, dir string) ([]string, error) {
	out := []string{filepath.Join(dir, "config.toml"), filepath.Join(dir, "store", "git_target")}
	git := filepath.Join(dir, "store", "git")
	found, err := machine.Look(ctx, m, git)
	if err != nil || !found[0].Dir {
		return out, err
	}
	inside, err := gitExclusions(ctx, m, git)
	return append(out, inside...), err
}

// protect makes each path r's policy excludes exist, outside the sandbox: playpen refuses a
// missing exclusion, and a worker could create the file later. It returns r's roots, whose exclusions
// those are.
func (p Playpen) protect(ctx context.Context, r Run) ([]root, error) {
	// jj writes config-id, and moves a config.toml of the store to the developer's own config,
	// now, so that no later jj finds one to move.
	if _, err := p.run(ctx, "jj", "jj", r.Project, "-R", r.Project, "--ignore-working-copy", "config", "path", "--repo"); err != nil {
		return nil, err
	}
	roots, err := r.roots(ctx, p.machine())
	if err != nil {
		return nil, err
	}
	var paths []string
	for _, root := range roots {
		for _, x := range root.Exclude {
			paths = append(paths, x.Path)
		}
	}
	found, err := machine.Look(ctx, p.machine(), paths...)
	if err != nil {
		return nil, err
	}
	legacy := filepath.Join(r.Project, ".jj", "repo", "config.toml")
	for i, path := range paths {
		if err := ensure(ctx, p.machine(), path, found[i], path == legacy); err != nil {
			return nil, fmt.Errorf("keeping %s read-only in the sandbox: %w", path, err)
		}
	}
	return roots, nil
}

// ensure creates path on m, where found is, when it is missing: hooks as a directory, commondir naming
// its own directory (git cannot read an empty one; with any, it ignores that directory's core.bare and
// core.worktree), and any other as an empty file. A symlink is refused, since the
// exclusion would cover its target and leave the link to be replaced; jj's own, which its move
// of config.toml leaves (jjLink), becomes a copy of its target.
func ensure(ctx context.Context, m machine.Machine, path string, found machine.Found, jjLink bool) error {
	var content []byte
	switch {
	case !found.Exists():
		switch filepath.Base(path) {
		case "hooks":
			return machine.MkdirAll(ctx, m, path)
		case "commondir":
			content = []byte(".\n")
		}
	case !found.Link:
		return nil
	case !jjLink:
		return errors.New("it is a symlink, which the worker could replace: make it a file or directory of its own")
	case found.Leads(): // else a link to nothing
		var err error
		if content, err = m.Run(ctx, machine.Command{Program: "cat", Args: []string{path}}); err != nil {
			return command.Failure("reading "+path, nil, err)
		}
	}
	return m.WriteFile(ctx, path, content, 0o644)
}
