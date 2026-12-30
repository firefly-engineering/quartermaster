package run

import (
	"context"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/firefly-engineering/quartermaster/worklog/internal/dispatch"
	"github.com/firefly-engineering/quartermaster/worklog/internal/environment"
	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
)

// cloneRemove fetches the commits of run's checkout, ws, a sandboxed run's clone of project (ADR 0025), into
// project, abandons those only that run keeps (abandonRun), in project and in the publisher's
// repository of a git project, removes the qm/<name>/... bookmarks for that run, then deletes ws, by
// its environment when it is away, on another machine.
// Its record is closed, so nothing publishes them again. A fetch or cleanup that fails leaves ws
// as it was, for the next refresh. Nothing is forgotten in project: a clone is no workspace of it.
//
// The clone is the worker's: it may hold any config, hooks or fsmonitor command, which git or jj
// run on `status`, a snapshot or a bookmark write. So nothing here ever runs either with the clone as
// its repository or its cwd: its commits are only collected, which runs none of its fsmonitor or
// hooks (TestRemoveCloneRunsNothingOfTheClone checks it). What is carried is therefore what the
// worker committed and bookmarked (jj) or put on a branch (git); uncommitted edits and
// unbookmarked commits go with the directory. An abandoned commit is hidden, not lost: it stays in
// the store until that is collected, to be had by its id.
func (d under) cloneRemove(ctx context.Context, project string, run environment.Placed, away bool) error {
	name := run.Name
	// Where the run's commits are visible: a jj project, or a git one's publisher repository.
	repoDir := project
	var err error
	if dispatch.IsJJ(project) {
		err = d.jjFetchRun(ctx, project, run)
	} else {
		repoDir = d.publisherJJ(run.Repo)
		err = d.collect(run).Fetch(ctx, filepath.Join(project, ".git"), gitCloneFetchRefspecs(name)...)
	}
	if err != nil {
		return fmt.Errorf("fetching the clone's commits into %s: %w", project, err)
	}
	return d.dropRun(ctx, project, repoDir, run, away)
}

// dropRun abandons what only run keeps in repoDir, where its commits are visible, removes its bookmarks in
// project, and deletes its checkout, through its environment when it is away.
func (d under) dropRun(ctx context.Context, project, repoDir string, run environment.Placed, away bool) error {
	ws, name := run.Path, run.Name
	if repoDir != "" {
		if err := d.abandonRun(ctx, repoDir, name); err != nil {
			return fmt.Errorf("abandoning %s's commits in %s: %w", name, repoDir, err)
		}
	}
	match := func(b string) bool { return strings.HasPrefix(b, qmPrefix+name+"/") }
	if err := d.dropProjectBookmarks(ctx, project, run.Repo, match); err != nil {
		return fmt.Errorf("removing %s's fetch-back bookmarks in %s: %w", name, project, err)
	}
	if away {
		return d.removeAway(run)
	}
	return os.RemoveAll(ws)
}

// dropProjectBookmarks removes every fetch-back bookmark under qm/* matching drop from project
// (and from the publisher's jj repository for a git project, when present). It is a no-op when
// the required tool is nil or project is neither a jj nor a git checkout.
func (d under) dropProjectBookmarks(ctx context.Context, project, repo string, drop func(string) bool) error {
	switch {
	case dispatch.IsJJ(project):
		if d.JJ == nil {
			return nil
		}
		return d.jjForgetBookmarks(ctx, project, drop)
	case isGitRepo(project):
		if d.Git == nil {
			return nil
		}
		if err := d.gitDeleteBranches(ctx, project, drop); err != nil {
			return err
		}
		return d.cleanPublisherBookmarks(ctx, repo, drop)
	default:
		return nil
	}
}

// cleanPublisherBookmarks imports git's updated refs into the publisher's jj repository for a git
// project (if it exists and holds any qm/* bookmark) and forgets any remaining matching local
// qm/* bookmarks there.
func (d under) cleanPublisherBookmarks(ctx context.Context, repo string, drop func(string) bool) error {
	pub := d.publisherJJ(repo)
	if pub == "" || d.JJ == nil {
		return nil
	}
	has, err := d.signingJJ(ctx, "-R", pub, "--ignore-working-copy", "bookmark", "list", "--all-remotes", "glob:"+qmPrefix+"*", "-T", `name ++ "\n"`)
	if err != nil {
		return err
	}
	if strings.TrimSpace(string(has)) == "" {
		return nil
	}
	if _, err := d.signingJJ(ctx, "-R", pub, "--ignore-working-copy", "git", "import"); err != nil {
		return err
	}
	return d.jjForgetBookmarks(ctx, pub, drop)
}

// hasProjectBookmark reports whether dropProjectBookmarks would find a bookmark matching drop. It
// only reads, so it needs no lock.
func (d under) hasProjectBookmark(ctx context.Context, project, repo string, drop func(string) bool) (bool, error) {
	var names []string
	var err error
	switch {
	case dispatch.IsJJ(project):
		if d.JJ != nil {
			names, err = d.jjBookmarks(ctx, project)
		}
	case isGitRepo(project):
		if d.Git == nil {
			return false, nil
		}
		names, err = d.gitBranches(ctx, project)
		if pub := d.publisherJJ(repo); err == nil && pub != "" && d.JJ != nil {
			var more []string
			more, err = d.jjBookmarks(ctx, pub)
			names = append(names, more...)
		}
	}
	return slices.ContainsFunc(names, drop), err
}

// jjBookmarks lists the local bookmarks under qm/* in repoDir.
func (d under) jjBookmarks(ctx context.Context, repoDir string) ([]string, error) {
	out, err := d.signingJJ(ctx, "-R", repoDir, "--ignore-working-copy", "bookmark", "list", "glob:"+qmPrefix+"*", "-T", `if(!remote, name ++ "\n")`)
	return strings.Fields(string(out)), err
}

// gitBranches lists the local branches under refs/heads/qm/ in project, without refs/heads/.
func (d under) gitBranches(ctx context.Context, project string) ([]string, error) {
	out, err := d.Git(ctx, "-C", project, "for-each-ref", "--format=%(refname)", "refs/heads/"+qmPrefix)
	names := strings.Fields(string(out))
	for i, n := range names {
		names[i] = strings.TrimPrefix(n, "refs/heads/")
	}
	return names, err
}

// jjForgetBookmarks forgets every local bookmark under qm/* in repoDir for which drop returns true.
func (d under) jjForgetBookmarks(ctx context.Context, repoDir string, drop func(string) bool) error {
	names, err := d.jjBookmarks(ctx, repoDir)
	if err != nil {
		return err
	}
	var args []string
	for _, b := range names {
		if drop(b) {
			args = append(args, "exact:"+b)
		}
	}
	if len(args) == 0 {
		return nil
	}
	_, err = d.signingJJ(ctx, append([]string{"-R", repoDir, "--ignore-working-copy", "bookmark", "forget", "--"}, args...)...)
	return err
}

// gitDeleteBranches deletes every local branch under refs/heads/qm/ in project for which drop
// returns true on the branch name (without refs/heads/).
func (d under) gitDeleteBranches(ctx context.Context, project string, drop func(string) bool) error {
	names, err := d.gitBranches(ctx, project)
	if err != nil {
		return err
	}
	for _, b := range names {
		if drop(b) {
			if _, err := d.Git(ctx, "-C", project, "update-ref", "-d", "refs/heads/"+b); err != nil {
				return err
			}
		}
	}
	return nil
}

// staleQMBookmark reports whether b, a local bookmark name, is a stale fetch-back bookmark:
// any qm/<run>/<rest> whose run is not live, or any nested qm/<run>/qm/... bookmark.
func staleQMBookmark(b string, live map[string]bool) bool {
	rest, ok := strings.CutPrefix(b, qmPrefix)
	if !ok {
		return false
	}
	name, sub, ok := strings.Cut(rest, "/")
	if !ok || name == "" {
		return false
	}
	return strings.HasPrefix(sub, qmPrefix) || !live[name]
}

// SweepBookmarks removes fetch-back bookmarks (qm/<run>/<name>) left by an earlier version
// (including nested ones) from every project configured or named by recs, keeping non-nested
// bookmarks of runs whose checkout is still live: recorded, and not in removed, the checkouts
// removed since recs were read. It returns a warning per project it could not sweep. A project with
// one to remove is swept under the run lock (spec §7), as a publish there has bookmarks of its own
// for a while; one with none takes no lock.
func (d Deps) SweepBookmarks(ctx context.Context, recs []*record.Record, removed map[string]bool) (warnings []string) {
	liveByPath := map[string]map[string]bool{}
	repoByPath := map[string]string{}
	addRepo := func(repo string) string {
		if repo == "" || strings.Contains(repo, "*") {
			return ""
		}
		project := d.Projects.Project(repo).Path
		if project != "" {
			if _, ok := repoByPath[project]; !ok {
				repoByPath[project] = repo
			}
		}
		return project
	}
	for _, repo := range slices.Sorted(maps.Keys(d.Projects.Repos)) {
		addRepo(repo)
	}
	for _, rec := range recs {
		addRepo(rec.Repo)
		for _, ws := range []string{rec.WS, rec.SpareWS} {
			if ws == "" {
				continue
			}
			owner, rname, name := dispatch.SplitCheckout(ws)
			if owner == "" || rname == "" {
				continue
			}
			project := addRepo(owner + "/" + rname)
			if project == "" || name == "" || removed[ws] {
				continue
			}
			if liveByPath[project] == nil {
				liveByPath[project] = map[string]bool{}
			}
			liveByPath[project][name] = true
		}
	}
	for _, project := range slices.Sorted(maps.Keys(repoByPath)) {
		live := liveByPath[project]
		drop := func(b string) bool { return staleQMBookmark(b, live) }
		if err := d.sweepProject(ctx, project, repoByPath[project], drop); err != nil {
			warnings = append(warnings, fmt.Sprintf("%s: removing stale fetch-back bookmarks in %s: %v", repoByPath[project], project, err))
		}
	}
	return warnings
}

// sweepProject is dropProjectBookmarks under the run lock, taken only when there is one to drop.
func (all Deps) sweepProject(ctx context.Context, project, repo string, drop func(string) bool) error {
	d := all.as(repo)
	if d.JJ == nil && d.Git == nil {
		return nil
	}
	if has, err := d.hasProjectBookmark(ctx, project, repo, drop); err != nil || !has {
		return err
	}
	unlock, err := d.lockRun(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	return d.dropProjectBookmarks(ctx, project, repo, drop)
}

// isGitRepo reports whether dir has a .git entry (a git checkout or worktree).
func isGitRepo(dir string) bool {
	_, err := os.Lstat(filepath.Join(dir, ".git"))
	return err == nil
}
