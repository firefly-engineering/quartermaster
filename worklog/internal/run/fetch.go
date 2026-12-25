package run

import (
	"context"
	"errors"
	"path/filepath"
	"strings"

	"github.com/firefly-engineering/quartermaster/worklog/internal/dispatch"
)

// The fetch of a sandboxed run's commits out of its clone: the publisher's, and the reconciler's
// when it removes the clone.

// QMPrefix namespaces a sandboxed clone's fetch-back bookmarks in its project (`qm/<run>/<name>`).
const QMPrefix = "qm/"

// GitCloneFetchRefspecs returns the git fetch refspecs that carry ws's branches into
// refs/heads/qm/<name>/* while excluding any qm/* branches already in ws.
func GitCloneFetchRefspecs(name string) []string {
	return []string{"+refs/heads/*:refs/heads/" + QMPrefix + name + "/*", "^refs/heads/" + QMPrefix + "*"}
}

// AbandonRun abandons in repoDir, a jj repository, the commits only the fetch-back bookmarks of
// run keep: ancestors of qm/<run>/... that are no ancestor of an immutable commit, another
// bookmark, origin's included, a tag or a workspace's working copy, and have no descendant but
// such commits, so nothing else is rebased. The bookmarks on them go with them.
func (d Deps) AbandonRun(ctx context.Context, repoDir, run string) error {
	if d.JJ == nil {
		return nil
	}
	mine := `glob:"` + QMPrefix + run + `/*"`
	only := "(::bookmarks(" + mine + ") ~ ::(immutable_heads() | bookmarks(~" + mine +
		") | remote_bookmarks() | tags() | working_copies()))"
	_, err := d.SigningJJ(ctx, "-R", repoDir, "--ignore-working-copy", "abandon", "-r", only+" ~ ::(~"+only+")")
	return err
}

// JJFetch fetches ws into the jj project, as the remote qm-<name>, added and removed for the
// fetch, and makes a local bookmark qm/<name>/<bookmark> of each fetched one whose name does not
// start with qm/, so its commits stay referenced for publishing once the remote is gone without
// ever nesting fetch-back bookmarks. What an earlier fetch of the run left is abandoned first
// (AbandonRun): the versions the publisher rewrote and did not push, and those the worker has
// since replaced.
func (d Deps) JJFetch(ctx context.Context, project, ws, name string) (err error) {
	if err := d.AbandonRun(ctx, project, name); err != nil {
		return err
	}
	remote := "qm-" + name
	jj := func(args ...string) (string, error) {
		out, err := d.SigningJJ(ctx, append([]string{"-R", project, "--ignore-working-copy"}, args...)...)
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
	if _, err := jj("git", "remote", "add", remote, ws); err != nil {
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
		if !ok || strings.HasPrefix(b, QMPrefix) {
			continue
		}
		if _, err := jj("bookmark", "set", "--allow-backwards", QMPrefix+name+"/"+b, "-r", id); err != nil {
			return err
		}
	}
	return nil
}

// PublisherJJ is the publisher's jj repository of repo, a git project; "" when it has none.
func (d Deps) PublisherJJ(repo string) string {
	if d.PublisherDir == "" {
		return ""
	}
	if dir := filepath.Join(d.PublisherDir, filepath.FromSlash(repo)); dispatch.IsJJ(dir) {
		return dir
	}
	return ""
}
