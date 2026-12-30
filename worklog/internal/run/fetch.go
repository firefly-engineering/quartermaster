package run

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"

	"github.com/firefly-engineering/quartermaster/worklog/internal/dispatch"
	"github.com/firefly-engineering/quartermaster/worklog/internal/environment"
)

// The fetch of a sandboxed run's commits out of its environment: the publisher's, and the one that
// precedes the clone's removal.

// qmPrefix namespaces a sandboxed clone's fetch-back bookmarks in its project (`qm/<run>/<name>`).
const qmPrefix = "qm/"

// gitCloneFetchRefspecs returns the git fetch refspecs that carry ws's branches into
// refs/heads/qm/<name>/* while excluding any qm/* branches already in ws.
func gitCloneFetchRefspecs(name string) []string {
	return []string{"+refs/heads/*:refs/heads/" + qmPrefix + name + "/*", "^refs/heads/" + qmPrefix + "*"}
}

// abandonRun abandons in repoDir, a jj repository, the commits only the fetch-back bookmarks of
// run keep: ancestors of qm/<run>/... that are no ancestor of an immutable commit, another
// bookmark, origin's included, a tag or a workspace's working copy, and have no descendant but
// such commits, so nothing else is rebased. The bookmarks on them go with them.
func (d under) abandonRun(ctx context.Context, repoDir, run string) error {
	if d.JJ == nil {
		return nil
	}
	mine := `glob:"` + qmPrefix + run + `/*"`
	only := "(::bookmarks(" + mine + ") ~ ::(immutable_heads() | bookmarks(~" + mine +
		") | remote_bookmarks() | tags() | working_copies()))"
	_, err := d.signingJJ(ctx, "-R", repoDir, "--ignore-working-copy", "abandon", "-r", only+" ~ ::(~"+only+")")
	return err
}

// jjFetchRun fetches the bookmarks of run, a sandboxed one, which has a store of its own, into
// the jj project as qm/<name>/<bookmark>. jj fetches from a remote alone, so the run's branches are
// handed over to a throwaway bare repository first, which borrows project's objects and so takes
// only the run's own, and jjFetch fetches that. It is <PublisherDir>/.fetch/<owner>/<repo>/<name>,
// which is no publisher's repository, as no owner's name starts with a dot. One a killed fetch left is replaced: the
// caller holds the run lock.
func (d under) jjFetchRun(ctx context.Context, project string, run environment.Placed) (err error) {
	if d.PublisherDir == "" {
		return errors.New("no state directory to fetch the run's commits through: set HOME or XDG_STATE_HOME")
	}
	handed := filepath.Join(d.PublisherDir, ".fetch", filepath.FromSlash(run.Repo), run.Name)
	if err := os.RemoveAll(handed); err != nil {
		return err
	}
	defer func() { err = errors.Join(err, os.RemoveAll(handed)) }()
	if err := d.borrow(ctx, project, handed); err != nil {
		return err
	}
	if err := d.collect(run).Fetch(ctx, handed, "+refs/heads/*:refs/heads/*"); err != nil {
		return err
	}
	return d.jjFetch(ctx, project, handed, run.Name)
}

// borrow makes the bare git repository dir, which borrows the objects of project, a jj or a git
// checkout: a fetch into it takes only what project lacks.
func (d under) borrow(ctx context.Context, project, dir string) error {
	store := filepath.Join(project, ".git")
	if dispatch.IsJJ(project) {
		out, err := d.signingJJ(ctx, "-R", project, "--ignore-working-copy", "git", "root")
		if err != nil {
			return err
		}
		store = strings.TrimSpace(string(out))
	}
	if _, err := d.Git(ctx, "init", "--quiet", "--bare", dir); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, "objects", "info", "alternates"), []byte(filepath.Join(store, "objects")+"\n"), 0o644)
}

// jjFetch fetches the repository at from into the jj project, as the remote qm-<name>, added and
// removed for the fetch, and makes a local bookmark qm/<name>/<bookmark> of each fetched one whose name does not
// start with qm/, so its commits stay referenced for publishing once the remote is gone without
// ever nesting fetch-back bookmarks. What an earlier fetch of the run left is abandoned first
// (abandonRun): the versions the publisher rewrote and did not push, and those the worker has
// since replaced.
func (d under) jjFetch(ctx context.Context, project, from, name string) (err error) {
	if err := d.abandonRun(ctx, project, name); err != nil {
		return err
	}
	remote := "qm-" + name
	jj := func(args ...string) (string, error) {
		out, err := d.signingJJ(ctx, append([]string{"-R", project, "--ignore-working-copy"}, args...)...)
		return string(out), err
	}
	// A remote left by a fetch whose removal failed is replaced.
	list, err := jj("git", "remote", "list")
	if err != nil {
		return err
	}
	if _, ok := dispatch.RemoteURL(list, remote); ok {
		if _, err := jj("git", "remote", "remove", remote); err != nil {
			return err
		}
	}
	if _, err := jj("git", "remote", "add", remote, from); err != nil {
		return err
	}
	defer func() {
		if _, rmErr := jj("git", "remote", "remove", remote); rmErr != nil {
			err = errors.Join(err, rmErr)
		}
	}()
	if _, err := jj("git", "fetch", "--remote", remote); err != nil {
		return err
	}
	// Commit ids, not names, go into the revsets: a bookmark's name is the worker's.
	fetched, err := jj("bookmark", "list", "--remote", remote, "-T",
		`if(normal_target, name ++ "\t" ++ normal_target.commit_id() ++ "\n")`)
	if err != nil {
		return err
	}
	for _, line := range strings.Split(fetched, "\n") {
		b, id, ok := strings.Cut(line, "\t")
		if !ok || strings.HasPrefix(b, qmPrefix) {
			continue
		}
		if _, err := jj("bookmark", "set", "--allow-backwards", qmPrefix+name+"/"+b, "-r", id); err != nil {
			return err
		}
	}
	return nil
}

// publisherJJ is the publisher's jj repository of repo, a git project; "" when it has none.
func (d Deps) publisherJJ(repo string) string {
	if d.PublisherDir == "" {
		return ""
	}
	if dir := filepath.Join(d.PublisherDir, filepath.FromSlash(repo)); dispatch.IsJJ(dir) {
		return dir
	}
	return ""
}
