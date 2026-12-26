package refresh

import (
	"context"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/firefly-engineering/quartermaster/worklog/internal/dispatch"
	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
	"github.com/firefly-engineering/quartermaster/worklog/internal/run"
)

// cloneRemove fetches the commits of ws, a sandboxed run's clone of project (ADR 0025), into
// project, abandons those only that run keeps (run.Deps.AbandonRun), in project and in the publisher's
// repository of a git project, removes the qm/<name>/... bookmarks for that run, then deletes ws.
// Its record is closed, so nothing publishes them again. A fetch or cleanup that fails leaves ws
// as it was, for the next refresh. Nothing is forgotten in project: a clone is no workspace of it.
//
// The clone is the worker's: it may hold any config, hooks or fsmonitor command, which git or jj
// run on `status`, a snapshot or a bookmark write. So refresh never runs either with the clone as
// its repository or its cwd. It only fetches, from project, with the clone as the remote's path,
// which git's upload-pack serves: it reads the clone's objects and refs and runs none of its
// fsmonitor or hooks (TestRemoveCloneRunsNothingOfTheClone checks it). What is carried is
// therefore what the worker committed and bookmarked (jj) or put on a branch (git); uncommitted
// edits and unbookmarked commits go with the directory. An abandoned commit is hidden, not lost:
// it stays in the store until that is collected, to be had by its id.
func (g *gatherer) cloneRemove(ctx context.Context, project, ws string) error {
	there, err := exists(ws)
	if err != nil {
		return err
	}
	if !there {
		return nil
	}
	owner, rname, name := dispatch.SplitCheckout(ws)
	// Where the run's commits are visible: a jj project, or a git one's publisher repository.
	repoDir := project
	if dispatch.IsJJ(project) {
		err = g.deps().JJFetch(ctx, project, ws, name)
	} else {
		repoDir = g.deps().PublisherJJ(owner + "/" + rname)
		_, err = g.Git(ctx, append([]string{"-C", project, "fetch", "--no-tags", ws}, run.GitCloneFetchRefspecs(name)...)...)
	}
	if err != nil {
		return fmt.Errorf("fetching the clone's commits into %s: %w", project, err)
	}
	if repoDir != "" {
		if err := g.deps().AbandonRun(ctx, repoDir, name); err != nil {
			return fmt.Errorf("abandoning %s's commits in %s: %w", name, repoDir, err)
		}
	}
	match := func(b string) bool { return strings.HasPrefix(b, run.QMPrefix+name+"/") }
	if err := g.dropProjectBookmarks(ctx, project, owner+"/"+rname, match); err != nil {
		return fmt.Errorf("removing %s's fetch-back bookmarks in %s: %w", name, project, err)
	}
	return os.RemoveAll(ws)
}

// dropProjectBookmarks removes every fetch-back bookmark under qm/* matching drop from project
// (and from the publisher's jj repository for a git project, when present). It is a no-op when
// the required tool is nil or project is neither a jj nor a git checkout.
func (g *gatherer) dropProjectBookmarks(ctx context.Context, project, repo string, drop func(string) bool) error {
	switch {
	case dispatch.IsJJ(project):
		if g.JJ == nil {
			return nil
		}
		return g.jjForgetBookmarks(ctx, project, drop)
	case isGitRepo(project):
		if g.Git == nil {
			return nil
		}
		if err := g.gitDeleteBranches(ctx, project, drop); err != nil {
			return err
		}
		return g.cleanPublisherBookmarks(ctx, repo, drop)
	default:
		return nil
	}
}

// cleanPublisherBookmarks imports git's updated refs into the publisher's jj repository for a git
// project (if it exists and holds any qm/* bookmark) and forgets any remaining matching local
// qm/* bookmarks there.
func (g *gatherer) cleanPublisherBookmarks(ctx context.Context, repo string, drop func(string) bool) error {
	pub := g.deps().PublisherJJ(repo)
	if pub == "" || g.JJ == nil {
		return nil
	}
	has, err := g.deps().SigningJJ(ctx, "-R", pub, "--ignore-working-copy", "bookmark", "list", "--all-remotes", "glob:"+run.QMPrefix+"*", "-T", `name ++ "\n"`)
	if err != nil {
		return err
	}
	if strings.TrimSpace(string(has)) == "" {
		return nil
	}
	if _, err := g.deps().SigningJJ(ctx, "-R", pub, "--ignore-working-copy", "git", "import"); err != nil {
		return err
	}
	return g.jjForgetBookmarks(ctx, pub, drop)
}

// jjForgetBookmarks forgets every local bookmark under qm/* in repoDir for which drop returns true.
func (g *gatherer) jjForgetBookmarks(ctx context.Context, repoDir string, drop func(string) bool) error {
	out, err := g.deps().SigningJJ(ctx, "-R", repoDir, "--ignore-working-copy", "bookmark", "list", "glob:"+run.QMPrefix+"*", "-T", `if(!remote, name ++ "\n")`)
	if err != nil {
		return err
	}
	var args []string
	for _, line := range strings.Split(string(out), "\n") {
		if b := strings.TrimSpace(line); b != "" && drop(b) {
			args = append(args, "exact:"+b)
		}
	}
	if len(args) == 0 {
		return nil
	}
	_, err = g.deps().SigningJJ(ctx, append([]string{"-R", repoDir, "--ignore-working-copy", "bookmark", "forget", "--"}, args...)...)
	return err
}

// gitDeleteBranches deletes every local branch under refs/heads/qm/ in project for which drop
// returns true on the branch name (without refs/heads/).
func (g *gatherer) gitDeleteBranches(ctx context.Context, project string, drop func(string) bool) error {
	out, err := g.Git(ctx, "-C", project, "for-each-ref", "--format=%(refname)", "refs/heads/"+run.QMPrefix)
	if err != nil {
		return err
	}
	for _, line := range strings.Split(string(out), "\n") {
		ref := strings.TrimSpace(line)
		if ref == "" {
			continue
		}
		if drop(strings.TrimPrefix(ref, "refs/heads/")) {
			if _, err := g.Git(ctx, "-C", project, "update-ref", "-d", ref); err != nil {
				return err
			}
		}
	}
	return nil
}

// staleQMBookmark reports whether b, a local bookmark name, is a stale fetch-back bookmark:
// any qm/<run>/<rest> whose run is not live, or any nested qm/<run>/qm/... bookmark.
func staleQMBookmark(b string, live map[string]bool) bool {
	rest, ok := strings.CutPrefix(b, run.QMPrefix)
	if !ok {
		return false
	}
	name, sub, ok := strings.Cut(rest, "/")
	if !ok || name == "" {
		return false
	}
	return strings.HasPrefix(sub, run.QMPrefix) || !live[name]
}

// sweepStaleBookmarks removes fetch-back bookmarks (qm/<run>/<name>) left by an earlier version
// (including nested ones) from every project Gather meets, keeping non-nested bookmarks of runs
// whose checkout is still live after this refresh.
func (g *gatherer) sweepStaleBookmarks(ctx context.Context, recs []*record.Record, p *Plan) {
	if g.JJ == nil && g.Git == nil {
		return
	}
	removedWS := map[string]bool{}
	for _, m := range p.moves {
		if m.Workspace != "" {
			removedWS[m.Workspace] = true
		}
	}
	for _, s := range p.spares {
		removedWS[s.ws] = true
	}
	liveByPath := map[string]map[string]bool{}
	repoByPath := map[string]string{}
	addRepo := func(repo string) string {
		if repo == "" || strings.Contains(repo, "*") {
			return ""
		}
		project := g.Projects.Project(repo).Path
		if project != "" {
			if _, ok := repoByPath[project]; !ok {
				repoByPath[project] = repo
			}
		}
		return project
	}
	for _, repo := range slices.Sorted(maps.Keys(g.Projects.Repos)) {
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
			if project == "" || name == "" || removedWS[ws] {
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
		if err := g.dropProjectBookmarks(ctx, project, repoByPath[project], drop); err != nil {
			p.warnings = append(p.warnings, fmt.Sprintf("%s: removing stale fetch-back bookmarks in %s: %v", repoByPath[project], project, err))
		}
	}
}

// isGitRepo reports whether dir has a .git entry (a git checkout or worktree).
func isGitRepo(dir string) bool {
	_, err := os.Lstat(filepath.Join(dir, ".git"))
	return err == nil
}
