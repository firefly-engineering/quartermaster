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

	"github.com/firefly-engineering/quartermaster/internal/command"
	"github.com/firefly-engineering/quartermaster/worklog/internal/checkout"
	"github.com/firefly-engineering/quartermaster/worklog/internal/machine"
	"github.com/firefly-engineering/quartermaster/worklog/internal/publish"
)

// excluded is what a clone keeps out of version control (ADR 0025): the worker's report file
// lives there, and a commit that took it would carry it to the remote.
const excluded = publish.ReportDir + "/"

// removeReport deletes any report file left in ws by an earlier run, without following a
// symlink at `.quartermaster` or at the report path itself and without running git or jj in the
// checkout. A `.quartermaster` that is not a directory (such as a symlink out of the checkout)
// is refused.
func removeReport(ws string) error {
	if there, err := reportDir(ws); err != nil || !there {
		return err
	}
	return os.RemoveAll(filepath.Join(ws, publish.ReportFile))
}

// reportDir reports whether ws has the directory of its report, refusing one that is not a directory.
func reportDir(ws string) (there bool, err error) {
	dir := filepath.Join(ws, filepath.Dir(publish.ReportFile))
	fi, err := os.Lstat(dir)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return false, nil
	case err != nil:
		return false, err
	case !fi.IsDir():
		return false, fmt.Errorf("%s is not a directory", dir)
	}
	return true, nil
}

// asideReport is a report set aside, under a name nothing reads, until its run's next agent is told.
// Nil is none.
type asideReport struct {
	report, aside string
	m             machine.Machine // the other machine it is on; nil is this one
	// back puts back one that the run's environment set aside, in a checkout it keeps itself.
	back func(context.Context) error
}

// asideSuffix ends the name of a report set aside.
const asideSuffix = ".sent-back"

// setReportAside renames ws's report, following no link, as removeReport. It returns nil when there is
// none.
func setReportAside(ws string) (*asideReport, error) {
	if there, err := reportDir(ws); err != nil || !there {
		return nil, err
	}
	report := filepath.Join(ws, publish.ReportFile)
	a := &asideReport{report: report, aside: report + asideSuffix}
	if err := os.RemoveAll(a.aside); err != nil { // the worker may have made anything there
		return nil, err
	}
	if err := os.Rename(a.report, a.aside); errors.Is(err, os.ErrNotExist) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	return a, nil
}

// restore puts the report back.
func (a *asideReport) restore(ctx context.Context) error {
	switch {
	case a == nil:
		return nil
	case a.back != nil:
		return a.back(context.WithoutCancel(ctx))
	case a.m != nil:
		return a.restoreAway()
	}
	return os.Rename(a.aside, a.report)
}

// discard deletes it. One that stays is harmless: nothing reads it, and the next set aside replaces it.
func (a *asideReport) discard() {
	switch {
	case a == nil || a.back != nil:
	case a.m != nil:
		_ = machine.Undo(context.Background(), a.m, a.aside)
	default:
		_ = os.RemoveAll(a.aside)
	}
}

// IsJJ reports whether dir is a jj repository (it has a .jj directory).
func IsJJ(dir string) bool { return checkout.IsJJ(dir) }

// cloneWorkspace makes ws a clone of project for a sandboxed run (ADR 0025), from project's own
// store with its objects hardlinked and no network: its remote-tracking refs are project's, its
// origin is project's origin over HTTPS, and it is checked out at project's trunk, colocated with
// jj when the project has .jj, else on a new git branch name (a jj clone makes no bookmark: the
// worker does). ws must be free: a checkout already there is workspace's to reuse.
//
// Everything done at ws goes through m, this machine (ADR 0033), whose store is cloned by its path: a run
// on another one gets awayClone's.
//
// A fresh dispatch needs the main checkout (its origin and its trunk are read from it), so there
// is no network clone to fall back on.
func (d Dispatcher) cloneWorkspace(ctx context.Context, m machine.Machine, project, ws, name string) (reused bool, err error) {
	if there, err := machine.Exists(ctx, m, ws); err != nil {
		return false, err
	} else if there {
		return false, taken(ws)
	}
	if err := machine.MkdirAll(ctx, m, filepath.Dir(ws)); err != nil {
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
		_, err := there(ctx, m, "git", filepath.Dir(ws), args...)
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
		func() error { return excludeOn(ctx, m, filepath.Join(ws, ".git")) },
		// Detach at trunk and clear any local branch git clone copied from store's HEAD, any
		// origin/qm/* ref, and the stale origin/HEAD before setting origin/HEAD and running jj init.
		func() error { return git("-C", ws, "checkout", "--quiet", "--detach", trunk) },
		func() error { return clearCloneRefs(ctx, m, ws) },
		// Point origin/HEAD at project's default branch on origin so jj git init sets trunk() to
		// <default>@origin with no warning.
		func() error {
			return d.setOriginHead(ctx, m, ws, cloneTarget{project: project, store: store, trunk: trunk, isJJ: isJJ,
				refs: func(args ...string) (string, error) {
					return there(ctx, m, "git", ws, append([]string{"-C", ws}, args...)...)
				}})
		},
	}
	if isJJ {
		steps = append(steps, func() error {
			// Making the clone writes an empty working-copy commit; dropping signing keeps it
			// from asking a locked signing agent. The publisher signs what it publishes.
			_, err := there(ctx, m, "jj", ws, "git", "init", "--colocate", "--config", "signing.behavior=drop", ws)
			return err
		})
	} else {
		steps = append(steps, func() error { return git("-C", ws, "switch", "--quiet", "-c", name) })
	}
	for _, step := range steps {
		if err := step(); err != nil {
			// A half-made clone would be taken for the run's.
			return false, errors.Join(err, machine.Undo(ctx, m, ws))
		}
	}
	return false, nil
}

// cloneTarget is the project a clone is made of, and refs, git run where its origin's branches are read:
// in the clone, or in the project's store.
type cloneTarget struct {
	project, store, trunk string
	isJJ                  bool
	refs                  func(args ...string) (string, error)
}

// setOriginHead points the clone's refs/remotes/origin/HEAD at project's default branch on origin
// when one can be identified; clearCloneRefs has already removed any stale one.
func (d Dispatcher) setOriginHead(ctx context.Context, m machine.Machine, ws string, c cloneTarget) error {
	branch := d.defaultBranch(ctx, c)
	if branch == "" {
		return nil
	}
	_, err := there(ctx, m, "git", ws, "-C", ws, "symbolic-ref", "refs/remotes/origin/HEAD", "refs/remotes/origin/"+branch)
	return err
}

// defaultBranch identifies project's default branch on origin, verified to exist under
// refs/remotes/origin/ by c.refs. For a jj project, its trunk() alias takes precedence over git's
// origin/HEAD (which may be stale); candidates matching c.trunk are preferred, then any origin
// branch at c.trunk (preferring main, master, trunk).
func (d Dispatcher) defaultBranch(ctx context.Context, c cloneTarget) string {
	originCommit := func(b string) (string, bool) {
		if b == "" || strings.HasPrefix(b, "qm/") {
			return "", false
		}
		out, err := c.refs("rev-parse", "--verify", "--quiet", "refs/remotes/origin/"+b+"^{commit}")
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
	out, err := c.refs("for-each-ref", "--points-at", c.trunk, "--format=%(refname:lstrip=3)", "refs/remotes/origin/")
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
func clearCloneRefs(ctx context.Context, m machine.Machine, ws string) error {
	if _, err := there(ctx, m, "git", ws, "-C", ws, "update-ref", "--no-deref", "-d", "refs/remotes/origin/HEAD"); err != nil {
		return err
	}
	out, err := there(ctx, m, "git", ws, "-C", ws, "for-each-ref", "--format=%(refname)", "refs/heads/", "refs/remotes/origin/qm/")
	if err != nil {
		return err
	}
	for _, line := range strings.Split(out, "\n") {
		if ref := strings.TrimSpace(line); ref != "" {
			if _, err := there(ctx, m, "git", ws, "-C", ws, "update-ref", "-d", ref); err != nil {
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

// exclude adds excluded to gitDir's info/exclude, once: jj honours it in every workspace of the
// store.
func exclude(gitDir string) error {
	path := filepath.Join(gitDir, "info", "exclude")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	old, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if b, added := withExcluded(old); added {
		return os.WriteFile(path, b, 0o644)
	}
	return nil
}

// maxExclude bounds the exclude file of a clone just made, which holds git's template.
const maxExclude = 1 << 20

// excludeOn is exclude for a clone just made on m, colocated or not.
func excludeOn(ctx context.Context, m machine.Machine, gitDir string) error {
	path := filepath.Join(gitDir, "info", "exclude")
	if err := machine.MkdirAll(ctx, m, filepath.Dir(path)); err != nil {
		return err
	}
	old, err := m.CopyOut(ctx, path, maxExclude)
	if errors.Is(err, machine.ErrNotRegular) {
		// git's template (init.templateDir) made it a link: the clone gets a file of its own instead.
		old, err = readLinked(ctx, m, path)
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if b, added := withExcluded(old); added {
		return m.WriteFile(ctx, path, b, 0o644)
	}
	return nil
}

// readLinked is the file that the link at path on m names, empty when there is none.
func readLinked(ctx context.Context, m machine.Machine, path string) ([]byte, error) {
	_, err := m.Run(ctx, machine.Command{Program: "test", Args: []string{"-e", path}})
	if exit := (*command.ExitError)(nil); errors.As(err, &exit) && exit.Code == 1 {
		return nil, nil
	}
	var b []byte
	if err == nil {
		b, err = m.Run(ctx, machine.Command{Program: "cat", Args: []string{path}, MaxOutput: maxExclude})
	}
	return b, command.Failure("reading "+path, nil, err)
}

// withExcluded is old, an exclude file, with excluded as a line; added is false when it had it.
func withExcluded(old []byte) (b []byte, added bool) {
	if slices.Contains(strings.Split(string(old), "\n"), excluded) {
		return old, false
	}
	if len(old) > 0 && !strings.HasSuffix(string(old), "\n") {
		old = append(old, '\n')
	}
	return append(old, excluded+"\n"...), true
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

// placeOriginBundle is originBundle to OriginBundle in ws, a sandboxed run's clone of project reused by a
// dispatch again. As cloneRemove in run, it runs no git or jj in the clone, whose config and hooks are
// the worker's: only the file lands in ws.
func (d Dispatcher) placeOriginBundle(ctx context.Context, project, ws string) error {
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
	return d.originBundle(ctx, project, func(_ string, bundle func(string) error) error { return bundle(path) })
}

// originBundleData is originBundle's file.
func (d Dispatcher) originBundleData(ctx context.Context, project string) (data []byte, err error) {
	err = d.originBundle(ctx, project, func(tmp string, bundle func(string) error) error {
		path := filepath.Join(tmp, "out.bundle")
		if err := bundle(path); err != nil {
			return err
		}
		data, err = os.ReadFile(path)
		return err
	})
	return data, err
}

// originBundle writes origin's branches, as `refs/remotes/origin/*`, to a bundle, so the worker of a run
// dispatched again can rebase onto a base that moved (ADR 0025): the sandbox cannot fetch. A throwaway
// bare repository fetches origin over HTTPS and writes the bundle.
//
// shortcut: the fetch and the bundle are of origin's whole history each time; borrow the
// project's objects (alternates) and bundle only what the clone lacks if repositories grow large.
func (d Dispatcher) originBundle(ctx context.Context, project string, use func(tmp string, bundle func(path string) error) error) (err error) {
	if d.TempDir == "" {
		return errors.New("no temporary directory for origin's branches")
	}
	remote, err := d.origin(ctx, project, IsJJ(project))
	if err != nil {
		return err
	}
	tmp, err := os.MkdirTemp(d.TempDir, "qm-origin-*")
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
	return use(tmp, func(path string) error {
		// git writes path.lock and renames it: an existing lock, a link the worker planted, fails it.
		_, err := d.run(ctx, "git", d.Host.Git, tmp, "-C", tmp, "bundle", "create", "-q", path, "--remotes=origin")
		return err
	})
}

// takeCommit brings ws, the checkout on the host of a run whose environment keeps its own
// (environment.Allows.OffHost), to commit of the repository gitDir, which has the run's collected ones, for
// an agent that reads the run there. No agent ever wrote in ws, so git may run in it, and its files stay
// plain (plainFiles), for an environment that takes them from there.
func (d Dispatcher) takeCommit(ctx context.Context, ws, gitDir, commit string) error {
	if _, err := d.run(ctx, "git", d.Host.Git, "", "-C", ws, "fetch", "--quiet", "--no-tags", "--recurse-submodules=no", gitDir, commit); err != nil {
		return err
	}
	if _, err := plainFiles(ws); err != nil {
		return err
	}
	_, err := d.run(ctx, "git", d.Host.Git, "", "-C", ws, "checkout", "--quiet", "--force", "--no-recurse-submodules", "--detach", commit)
	return err
}
