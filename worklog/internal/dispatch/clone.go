package dispatch

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// excluded is what a clone keeps out of version control (ADR 0025): the worker's report file
// lives there, and a commit that took it would carry it to the remote.
const excluded = ".quartermaster/"

// ReportFile is a sandboxed worker's report path, relative to the checkout's root (ADR 0025).
// It is never committed.
const ReportFile = ".quartermaster/report.json"

// removeReport deletes any report file left in ws by an earlier run, without following a
// symlink at `.quartermaster` or at the report path itself and without running git or jj in the
// checkout. A `.quartermaster` that is not a directory (such as a symlink out of the checkout)
// is refused.
func removeReport(ws string) error {
	dir := filepath.Join(ws, filepath.Dir(ReportFile))
	if fi, err := os.Lstat(dir); errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	} else if !fi.IsDir() {
		return fmt.Errorf("%s is not a directory", dir)
	}
	return os.RemoveAll(filepath.Join(ws, ReportFile))
}

// IsClone reports whether the checkout at ws is a clone of its project (a sandboxed run's), as
// opposed to a workspace or worktree of it (ADR 0004). It is told by the checkout itself: a clone
// owns its store, a `.jj/repo` directory (a workspace's is a file pointing into the project's),
// or, with no .jj, a `.git` directory (a worktree's is a file). A path with neither is no clone.
func IsClone(ws string) bool {
	if fi, err := os.Stat(filepath.Join(ws, ".jj", "repo")); err == nil {
		return fi.IsDir()
	}
	if _, err := os.Stat(filepath.Join(ws, ".jj")); err == nil {
		return false
	}
	fi, err := os.Lstat(filepath.Join(ws, ".git"))
	return err == nil && fi.IsDir()
}

// IsJJ reports whether dir is a jj repository (it has a .jj directory).
func IsJJ(dir string) bool {
	fi, err := os.Stat(filepath.Join(dir, ".jj"))
	return err == nil && fi.IsDir()
}

// cloneWorkspace makes ws a clone of project for a sandboxed run (ADR 0025), from project's own
// store with its objects hardlinked and no network: its remote-tracking refs are project's, its
// origin is project's origin over HTTPS, and it is checked out at project's trunk, colocated with
// jj when the project has .jj, else on a new git branch name (a jj clone makes no bookmark: the
// worker does). ws must be free: a checkout already there is workspace's to reuse.
//
// A fresh dispatch needs the main checkout (its origin and its trunk are read from it), so there
// is no network clone to fall back on.
func (d Dispatcher) cloneWorkspace(ctx context.Context, project, ws, name string) (reused bool, err error) {
	if err := free(ws); err != nil {
		return false, err
	}
	isJJ := IsJJ(project)
	remote, err := d.origin(ctx, project, isJJ)
	if err != nil {
		return false, err
	}
	store, err := d.gitDir(ctx, project, isJJ)
	if err != nil {
		return false, err
	}
	trunk, err := d.trunk(ctx, project, isJJ)
	if err != nil {
		return false, err
	}
	git := func(args ...string) error {
		_, err := d.run(ctx, "git", d.Host.Git, filepath.Dir(ws), args...)
		return err
	}
	steps := []func() error{
		func() error { return git("clone", "--local", "--no-checkout", store, ws) },
		// The clone's origin/* are project's branches; project's own origin/* replace them, as a
		// clone of the remote would have them. A jj store keeps no branches, only those.
		func() error {
			return git("-C", ws, "fetch", "--prune", "--no-tags", store, "+refs/remotes/origin/*:refs/remotes/origin/*")
		},
		func() error { return git("-C", ws, "remote", "set-url", "origin", HTTPSURL(remote)) },
		func() error { return exclude(filepath.Join(ws, ".git")) },
		// Detach at trunk and clear any local branch git clone copied from store's HEAD, any
		// origin/qm/* ref, and the stale origin/HEAD before setting origin/HEAD and running jj init.
		func() error { return git("-C", ws, "checkout", "--quiet", "--detach", trunk) },
		func() error { return d.clearCloneRefs(ctx, ws) },
		// Point origin/HEAD at project's default branch on origin so jj git init sets trunk() to
		// <default>@origin with no warning.
		func() error { return d.setOriginHead(ctx, cloneTarget{project, store, ws, trunk, isJJ}) },
	}
	if isJJ {
		steps = append(steps, func() error {
			// Making the clone writes an empty working-copy commit; dropping signing keeps it
			// from asking a locked signing agent. The publisher signs what it publishes.
			_, err := d.run(ctx, "jj", d.Host.JJ, ws, "git", "init", "--colocate", "--config", "signing.behavior=drop", ws)
			return err
		})
	} else {
		steps = append(steps, func() error { return git("-C", ws, "switch", "--quiet", "-c", name) })
	}
	for _, step := range steps {
		if err := step(); err != nil {
			return false, errors.Join(err, os.RemoveAll(ws))
		}
	}
	return false, nil
}

// cloneTarget bundles the project and clone paths used while configuring a fresh clone's refs.
type cloneTarget struct {
	project, store, ws, trunk string
	isJJ                      bool
}

// setOriginHead points the clone's refs/remotes/origin/HEAD at project's default branch on origin
// when one can be identified; clearCloneRefs has already removed any stale one.
func (d Dispatcher) setOriginHead(ctx context.Context, c cloneTarget) error {
	branch := d.defaultBranch(ctx, c)
	if branch == "" {
		return nil
	}
	_, err := d.run(ctx, "git", d.Host.Git, c.ws, "-C", c.ws, "symbolic-ref", "refs/remotes/origin/HEAD", "refs/remotes/origin/"+branch)
	return err
}

// defaultBranch identifies project's default branch on origin, verified to exist under
// refs/remotes/origin/ in c.ws. For a jj project, its trunk() alias takes precedence over git's
// origin/HEAD (which may be stale); candidates matching c.trunk are preferred, then any origin
// branch at c.trunk (preferring main, master, trunk).
func (d Dispatcher) defaultBranch(ctx context.Context, c cloneTarget) string {
	originCommit := func(b string) (string, bool) {
		if b == "" || strings.HasPrefix(b, "qm/") {
			return "", false
		}
		out, err := d.run(ctx, "git", d.Host.Git, c.ws, "-C", c.ws, "rev-parse", "--verify", "--quiet", "refs/remotes/origin/"+b+"^{commit}")
		if err != nil {
			return "", false
		}
		return strings.TrimSpace(out), true
	}
	var candidates []string
	if c.isJJ {
		if out, err := d.run(ctx, "jj", d.Host.JJ, c.project, "-R", c.project, "--ignore-working-copy", "config", "get", `revset-aliases."trunk()"`); err == nil {
			if b := trunkAliasBranch(out); b != "" {
				candidates = append(candidates, b)
			}
		}
	}
	if out, err := d.run(ctx, "git", d.Host.Git, c.project, "--git-dir", c.store, "symbolic-ref", "--quiet", "refs/remotes/origin/HEAD"); err == nil {
		if b, ok := strings.CutPrefix(strings.TrimSpace(out), "refs/remotes/origin/"); ok && b != "" {
			candidates = append(candidates, b)
		}
	}
	var fallback string
	for _, b := range candidates {
		commit, ok := originCommit(b)
		if !ok {
			continue
		}
		if commit == c.trunk {
			return b
		}
		if fallback == "" {
			fallback = b
		}
	}
	out, err := d.run(ctx, "git", d.Host.Git, c.ws, "-C", c.ws, "for-each-ref", "--points-at", c.trunk, "--format=%(refname:lstrip=3)", "refs/remotes/origin/")
	if err == nil {
		var branches []string
		for _, line := range strings.Split(out, "\n") {
			if b := strings.TrimSpace(line); b != "" && b != "HEAD" && !strings.HasPrefix(b, "qm/") {
				branches = append(branches, b)
			}
		}
		for _, pref := range []string{"main", "master", "trunk"} {
			if slices.Contains(branches, pref) {
				return pref
			}
		}
		if len(branches) > 0 {
			return branches[0]
		}
	}
	return fallback
}

// trunkAliasBranch extracts a branch name from a jj revset-aliases."trunk()" value such as
// "main@origin", "\"release/1\"@origin", or "main". Complex revsets and other remotes return "".
func trunkAliasBranch(s string) string {
	s = strings.TrimSpace(s)
	if before, remote, ok := strings.Cut(s, "@"); ok {
		if remote != "origin" {
			return ""
		}
		s = before
	}
	if len(s) >= 2 && s[0] == '"' && s[len(s)-1] == '"' {
		s = s[1 : len(s)-1]
	}
	if s == "" || strings.ContainsAny(s, " \t\n()|&~") {
		return ""
	}
	return s
}

// clearCloneRefs deletes every local branch (refs/heads/*), any origin qm/* ref, and the stale
// refs/remotes/origin/HEAD in ws. HEAD must be detached.
func (d Dispatcher) clearCloneRefs(ctx context.Context, ws string) error {
	if _, err := d.run(ctx, "git", d.Host.Git, ws, "-C", ws, "update-ref", "--no-deref", "-d", "refs/remotes/origin/HEAD"); err != nil {
		return err
	}
	out, err := d.run(ctx, "git", d.Host.Git, ws, "-C", ws, "for-each-ref", "--format=%(refname)", "refs/heads/", "refs/remotes/origin/qm/")
	if err != nil {
		return err
	}
	for _, line := range strings.Split(out, "\n") {
		if ref := strings.TrimSpace(line); ref != "" {
			if _, err := d.run(ctx, "git", d.Host.Git, ws, "-C", ws, "update-ref", "-d", ref); err != nil {
				return err
			}
		}
	}
	return nil
}

// gitDir is the git directory of project's store: its .git, or a jj project's backing store.
func (d Dispatcher) gitDir(ctx context.Context, project string, isJJ bool) (string, error) {
	var out string
	var err error
	if isJJ {
		out, err = d.run(ctx, "jj", d.Host.JJ, project, "-R", project, "--ignore-working-copy", "git", "root")
	} else {
		out, err = d.run(ctx, "git", d.Host.Git, project, "-C", project, "rev-parse", "--absolute-git-dir")
	}
	return strings.TrimSpace(out), err
}

// trunk is project's trunk commit: jj's trunk(), or git's origin/HEAD, else its HEAD.
func (d Dispatcher) trunk(ctx context.Context, project string, isJJ bool) (string, error) {
	var out string
	var err error
	if isJJ {
		out, err = d.run(ctx, "jj", d.Host.JJ, project, "-R", project, "--ignore-working-copy", "log", "-r", "trunk()", "--no-graph", "-T", "commit_id")
	} else if out, err = d.run(ctx, "git", d.Host.Git, project, "-C", project, "rev-parse", "--verify", "--quiet", "refs/remotes/origin/HEAD^{commit}"); err != nil {
		out, err = d.run(ctx, "git", d.Host.Git, project, "-C", project, "rev-parse", "--verify", "HEAD^{commit}")
	}
	return strings.TrimSpace(out), err
}

// origin is the URL of project's origin remote.
func (d Dispatcher) origin(ctx context.Context, project string, isJJ bool) (string, error) {
	if !isJJ {
		out, err := d.run(ctx, "git", d.Host.Git, project, "-C", project, "remote", "get-url", "origin")
		return strings.TrimSpace(out), err
	}
	out, err := d.run(ctx, "jj", d.Host.JJ, project, "-R", project, "--ignore-working-copy", "git", "remote", "list")
	if err != nil {
		return "", err
	}
	if u, ok := RemoteURL(out, "origin"); ok {
		return u, nil
	}
	return "", fmt.Errorf("%s has no origin remote to clone: a sandboxed run works in a clone of it", project)
}

// RemoteURL finds the remote name in the output of `jj git remote list`, `<name> <url>` lines,
// and returns its URL.
func RemoteURL(list, name string) (string, bool) {
	for _, line := range strings.Split(list, "\n") {
		if n, u, ok := strings.Cut(strings.TrimSpace(line), " "); ok && n == name {
			return strings.TrimSpace(u), true
		}
	}
	return "", false
}

// exclude adds excluded to gitDir's info/exclude, once: jj honours it in a colocated clone and
// in every workspace of the store.
func exclude(gitDir string) error {
	path := filepath.Join(gitDir, "info", "exclude")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	old, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if slices.Contains(strings.Split(string(old), "\n"), excluded) {
		return nil
	}
	if len(old) > 0 && !strings.HasSuffix(string(old), "\n") {
		old = append(old, '\n')
	}
	return os.WriteFile(path, append(old, excluded+"\n"...), 0o644)
}

// HTTPSURL is raw with an SSH GitHub remote, `git@github.com:o/r.git` or
// `ssh://git@github.com/o/r.git`, rewritten to its HTTPS form; any other URL is returned as it
// is, as a sandboxed run holds no SSH key, but what is not GitHub's is not guessed.
func HTTPSURL(raw string) string {
	const host = "github.com"
	if strings.HasPrefix(raw, "ssh://") {
		u, err := url.Parse(raw)
		if err != nil || u.Hostname() != host || u.Path == "" {
			return raw
		}
		return "https://" + host + u.Path
	}
	if strings.Contains(raw, "://") {
		return raw
	}
	// The scp-like form: [user@]host:path, with no scheme and no slash before the colon.
	hostPart, path, ok := strings.Cut(raw, ":")
	if !ok || strings.Contains(hostPart, "/") {
		return raw
	}
	if _, h, found := strings.Cut(hostPart, "@"); found {
		hostPart = h
	}
	if hostPart != host || path == "" {
		return raw
	}
	return "https://" + host + "/" + strings.TrimPrefix(path, "/")
}

// OriginBundle is where a reused clone finds origin's branches (originBundle), relative to it.
const OriginBundle = ".quartermaster/origin.bundle"

// BundleNote tells a sandboxed worker, which cannot fetch, how to take origin's branches from
// OriginBundle.
const BundleNote = "Your checkout cannot fetch: origin's branches as of this dispatch are in `" + OriginBundle + "`. " +
	"Bring them in with `git fetch " + OriginBundle + " '+refs/remotes/origin/*:refs/remotes/origin/*'`, " +
	"after which jj sees each as `<branch>@origin`."

// originBundle writes origin's branches, as `refs/remotes/origin/*`, to OriginBundle in ws, a
// sandboxed run's clone of project reused by a dispatch again, so its worker can rebase onto a base
// that moved (ADR 0025): the sandbox cannot fetch. As cloneRemove in refresh, it runs no git or jj
// in the clone, whose config and hooks are the worker's: a throwaway bare repository fetches origin
// over HTTPS and writes the bundle, and only the file lands in ws.
//
// shortcut: the fetch and the bundle are of origin's whole history each time; borrow the
// project's objects (alternates) and bundle only what the clone lacks if repositories grow large.
func (d Dispatcher) originBundle(ctx context.Context, project, ws string) (err error) {
	dir := filepath.Join(ws, filepath.Dir(OriginBundle))
	// The worker could have made the directory a link out of its checkout.
	if fi, err := os.Lstat(dir); errors.Is(err, os.ErrNotExist) {
		if err := os.Mkdir(dir, 0o755); err != nil {
			return err
		}
	} else if err != nil {
		return err
	} else if !fi.IsDir() {
		return fmt.Errorf("%s is not a directory", dir)
	}
	path := filepath.Join(ws, OriginBundle)
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	remote, err := d.origin(ctx, project, IsJJ(project))
	if err != nil {
		return err
	}
	tmp, err := os.MkdirTemp("", "qm-origin-*")
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, os.RemoveAll(tmp)) }()
	if _, err := d.run(ctx, "git", d.Host.Git, tmp, "init", "--bare", "-q", tmp); err != nil {
		return err
	}
	if _, err := d.run(ctx, "git", d.Host.Git, tmp, "-C", tmp, "fetch", "--no-tags", "-q", HTTPSURL(remote), "+refs/heads/*:refs/remotes/origin/*"); err != nil {
		return err
	}
	// git writes path.lock and renames it: an existing lock, a link the worker planted, fails it.
	_, err = d.run(ctx, "git", d.Host.Git, tmp, "-C", tmp, "bundle", "create", "-q", path, "--remotes=origin")
	return err
}
