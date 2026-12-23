package refresh

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/firefly-engineering/quartermaster/worklog/internal/dispatch"
)

// cloneRemove fetches the commits of ws, a sandboxed run's clone of project (ADR 0025), into
// project, then deletes ws. A fetch that fails leaves ws as it was, for the next refresh. Nothing
// is forgotten in project: a clone is no workspace of it.
//
// The clone is the worker's: it may hold any config, hooks or fsmonitor command, which git or jj
// run on `status`, a snapshot or a bookmark write. So refresh never runs either with the clone as
// its repository or its cwd. It only fetches, from project, with the clone as the remote's path,
// which git's upload-pack serves: it reads the clone's objects and refs and runs none of its
// fsmonitor or hooks (TestRemoveCloneRunsNothingOfTheClone checks
// it). What is carried is therefore what the worker committed and bookmarked (jj) or put on a branch (git); uncommitted edits and unbookmarked commits go with
// the directory.
//
// The clone's bookmarks land in project as `qm/<name>/<bookmark>`, never as a bookmark of the
// project's own, whatever the worker named them.
func (g *gatherer) cloneRemove(ctx context.Context, project, ws string) error {
	there, err := exists(ws)
	if err != nil {
		return err
	}
	if !there {
		return nil
	}
	_, _, name := dispatch.SplitCheckout(ws)
	if dispatch.IsJJ(project) {
		err = g.jjFetch(ctx, project, ws, name)
	} else {
		_, err = g.Git(ctx, "-C", project, "fetch", "--no-tags", ws, "+refs/heads/*:refs/heads/qm/"+name+"/*")
	}
	if err != nil {
		return fmt.Errorf("fetching the clone's commits into %s: %w", project, err)
	}
	return os.RemoveAll(ws)
}

// jjFetch fetches ws into the jj project, as the remote qm-<name>, added and removed for the
// fetch, and makes a local bookmark qm/<name>/<bookmark> of each fetched one, so its commits stay
// referenced once the remote is gone.
func (g *gatherer) jjFetch(ctx context.Context, project, ws, name string) (err error) {
	remote := "qm-" + name
	jj := func(args ...string) (string, error) {
		out, err := g.signingJJ(ctx, append([]string{"-R", project, "--ignore-working-copy"}, args...)...)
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
		if !ok {
			continue
		}
		if _, err := jj("bookmark", "set", "--allow-backwards", "qm/"+name+"/"+b, "-r", id); err != nil {
			return err
		}
	}
	return nil
}
