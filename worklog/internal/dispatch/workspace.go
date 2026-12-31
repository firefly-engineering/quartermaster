package dispatch

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/firefly-engineering/quartermaster/internal/command"
	"github.com/firefly-engineering/quartermaster/worklog/internal/checkout"
	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/hosttools"
	"github.com/firefly-engineering/quartermaster/worklog/internal/machine"
)

// FetchTrunk brings trunk of repo's main checkout up to date with origin when `[dispatch] fetch_trunk` asks
// for it (checkout.FetchTrunk), under repo's GitHub identity, for whatever reads trunk next. why is a warning
// that trunk is as last fetched, in one line, "" for none. wait is the longest it may take, zero for the usual.
func FetchTrunk(ctx context.Context, cfg config.Config, host hosttools.Tools, repo string, wait time.Duration) (why string) {
	path := cfg.Projects.Project(repo).Path
	if !cfg.Dispatch.FetchTrunk || path == "" { // which whoever reads trunk refuses
		return ""
	}
	if err := checkout.FetchTrunk(ctx, host.For(repo), path, cmp.Or(wait, checkout.FetchWait)); err != nil {
		return fmt.Sprintf("%s: its trunk is as last fetched: %s", repo, strings.Join(strings.Fields(err.Error()), " "))
	}
	return ""
}

// workspace makes ws, named name, the ref's workspace of project: with `jj workspace add`
// when the project has .jj, else with `git worktree add` (ADR 0004). An existing workspace
// of that name at ws is reused, never clobbered; one elsewhere, or anything else at ws, is
// refused with its path. A new one starts where the project's own checkout stands, or at trunk with
// `[dispatch] fetch_trunk`, but for a worktree of a branch called name that is there already. sandbox is the project's sandbox_checkout for a sandboxed run, "" for
// one that is not (ADR 0025): config.CheckoutClone gets a clone of the project, made unconfined
// (cloneWorkspace); config.CheckoutWorkspace a jj workspace, with .quartermaster/ excluded in the
// project's store, and is refused for a git project. key names the project in that refusal.
func (d Dispatcher) workspace(ctx context.Context, key, project, ws, name, sandbox string) (reused bool, err error) {
	// A checkout of this run already at ws is kept as it is, whatever the harness's sandbox is now:
	// a clone, or a workspace or worktree that jjWorkspace and gitWorktree find.
	if checkout.IsClone(ws) {
		return true, nil
	}
	_, statErr := os.Lstat(ws)
	switch {
	case sandbox == config.CheckoutClone && statErr != nil:
		return d.cloneWorkspace(ctx, machine.Local(d.Host), project, ws, name)
	case sandbox == config.CheckoutWorkspace:
		if err := config.CheckCheckout(key, sandbox, project); err != nil {
			return false, err
		}
		store, err := d.gitDir(ctx, project, true)
		if err != nil {
			return false, err
		}
		if err := exclude(store); err != nil {
			return false, err
		}
	}
	if IsJJ(project) {
		return d.jjWorkspace(ctx, project, ws, name)
	}
	return d.gitWorktree(ctx, project, ws, name)
}

func (d Dispatcher) jjWorkspace(ctx context.Context, project, ws, name string) (bool, error) {
	// Reading needs no snapshot of the project's working copy.
	jj := func(args ...string) (string, error) {
		return d.run(ctx, "jj", d.Host.JJ, project, append([]string{"-R", project, "--ignore-working-copy"}, args...)...)
	}
	out, err := jj("workspace", "list", "-T", `name ++ "\n"`)
	if err != nil {
		return false, err
	}
	if slices.Contains(strings.Split(out, "\n"), name) {
		at, err := jj("workspace", "root", "--name", name)
		if err != nil {
			return false, err
		}
		if at = strings.TrimSpace(at); samePath(at, ws) {
			if fi, err := os.Stat(ws); err != nil || !fi.IsDir() {
				return false, fmt.Errorf("jj workspace %s of %s is at %s, which is gone: run `jj workspace forget %s` in %s first",
					name, project, ws, name, project)
			}
			return true, nil
		}
		return false, fmt.Errorf("jj workspace %s of %s is at %s, not %s: forget or rename it first", name, project, at, ws)
	}
	if err := free(ws); err != nil {
		return false, err
	}
	// Adding a workspace writes an empty working-copy commit; dropping signing keeps a fresh
	// dispatch from asking a locked signing agent. Sandboxed work is signed by the publisher, and
	// an unsandboxed worker's commits are signed when described and pushed.
	add := []string{"-R", project, "workspace", "add", "--config", "signing.behavior=drop", "--name", name}
	if d.Config.Dispatch.FetchTrunk {
		trunk, err := d.trunk(ctx, project, true)
		if err != nil {
			return false, err
		}
		if strings.Trim(trunk, "0") != "" { // the root commit, of a project with no trunk
			add = append(add, "--revision", trunk)
		}
	}
	if _, err = d.run(ctx, "jj", d.Host.JJ, project, append(add, ws)...); err != nil {
		return false, errors.Join(err, d.jjCleanup(ctx, project, ws, name))
	}
	return false, nil
}

// jjCleanup undoes a failed `jj workspace add` of ws, which was free before it ran: it forgets
// the workspace when jj registered it, removes the directory, and prunes the git worktree record
// the add made in project, so the next attempt finds nothing in its way. Callers reach it only
// for a ws they found free, never for a checkout that was there before.
func (d Dispatcher) jjCleanup(ctx context.Context, project, ws, name string) error {
	var errs []error
	out, err := d.run(ctx, "jj", d.Host.JJ, project, "-R", project, "--ignore-working-copy", "workspace", "list", "-T", `name ++ "\n"`)
	switch {
	case err != nil:
		errs = append(errs, err)
	case slices.Contains(strings.Split(out, "\n"), name):
		if _, err := d.run(ctx, "jj", d.Host.JJ, project, "-R", project, "--ignore-working-copy", "workspace", "forget", name); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(append(errs, d.removeMade(ctx, project, ws))...)
}

// removeMade deletes ws and prunes project's git worktree records, which no longer have a
// directory to point at. A project with no .git has no records to prune.
func (d Dispatcher) removeMade(ctx context.Context, project, ws string) error {
	var errs []error
	if err := os.RemoveAll(ws); err != nil {
		errs = append(errs, fmt.Errorf("removing the half-made checkout: %w", err))
	}
	if _, err := os.Lstat(filepath.Join(project, ".git")); err == nil {
		if _, err := d.run(ctx, "git", d.Host.Git, project, "-C", project, "worktree", "prune"); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (d Dispatcher) gitWorktree(ctx context.Context, project, ws, name string) (bool, error) {
	git := func(args ...string) (string, error) {
		return d.run(ctx, "git", d.Host.Git, project, append([]string{"-C", project}, args...)...)
	}
	// A worktree whose directory is gone would still hold its path and branch.
	if _, err := git("worktree", "prune"); err != nil {
		return false, err
	}
	out, err := git("worktree", "list", "--porcelain", "-z")
	if err != nil {
		return false, err
	}
	branch := "refs/heads/" + name
	for _, w := range worktrees(out) {
		switch {
		case samePath(w.path, ws) && w.branch == branch:
			return true, nil
		case samePath(w.path, ws):
			return false, fmt.Errorf("%s is a worktree of %s, not on branch %s", ws, project, name)
		case w.branch == branch:
			return false, fmt.Errorf("branch %s of %s is checked out at %s, not %s: remove that worktree first", name, project, w.path, ws)
		}
	}
	if err := free(ws); err != nil {
		return false, err
	}
	add := []string{"worktree", "add", "-b", name, ws}
	if _, err := git("rev-parse", "--verify", "--quiet", branch); err == nil {
		add = []string{"worktree", "add", ws, name}
	} else if d.Config.Dispatch.FetchTrunk {
		trunk, err := d.trunk(ctx, project, false)
		if err != nil {
			return false, err
		}
		add = append(add, trunk)
	}
	if _, err := git(add...); err != nil {
		return false, errors.Join(err, d.removeMade(ctx, project, ws))
	}
	return false, nil
}

type worktree struct{ path, branch string }

// worktrees reads `git worktree list --porcelain -z`: NUL-terminated `<key> <value>` lines,
// each worktree's ended by an empty one.
func worktrees(out string) []worktree {
	var ws []worktree
	for _, line := range strings.Split(out, "\x00") {
		k, v, _ := strings.Cut(line, " ")
		switch k {
		case "worktree":
			ws = append(ws, worktree{path: v})
		case "branch":
			if len(ws) > 0 {
				ws[len(ws)-1].branch = v
			}
		}
	}
	return ws
}

// free makes ws's parent and checks nothing is at ws itself.
func free(ws string) error {
	if _, err := os.Lstat(ws); err == nil {
		return taken(ws)
	}
	return os.MkdirAll(filepath.Dir(ws), 0o755)
}

// taken is a checkout refused because something else is at ws.
func taken(ws string) error {
	return fmt.Errorf("%s exists and is not the ref's workspace: move it away first", ws)
}

// samePath reports whether a and b name one directory, through symlinks.
func samePath(a, b string) bool { return resolvePath(a) == resolvePath(b) }

// resolvePath is p cleaned with its symlinks resolved. A gone path resolves through its deepest
// existing parent, as /var is /private/var on macOS.
func resolvePath(p string) string {
	if r, err := filepath.EvalSymlinks(p); err == nil {
		return r
	}
	if dir := filepath.Dir(p); dir != p {
		return filepath.Join(resolvePath(dir), filepath.Base(p))
	}
	return filepath.Clean(p)
}

// run runs bin, named what in errors, with args in dir, and returns its stdout.
func (d Dispatcher) run(ctx context.Context, what string, bin hosttools.Exec, dir string, args ...string) (string, error) {
	if bin == nil {
		return "", command.NotFound(what)
	}
	out, err := bin(ctx, dir, args...)
	return string(out), command.Failure(what, args[:min(len(args), 4)], err)
}

// there runs program with args in dir on m, and returns its stdout.
func there(ctx context.Context, m machine.Machine, program, dir string, args ...string) (string, error) {
	out, err := m.Run(ctx, machine.Command{Program: program, Dir: dir, Args: args})
	return string(out), command.Failure(program, args[:min(len(args), 4)], err)
}
