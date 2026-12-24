package refresh

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/firefly-engineering/quartermaster/worklog/internal/dispatch"
	"github.com/firefly-engineering/quartermaster/worklog/internal/publish"
	"github.com/firefly-engineering/quartermaster/worklog/internal/signing"
)

// publisherRepo is the jj repository the publisher runs its jj commands in for project, the
// main checkout of repo (spec §9.2, ADR 0025): project itself when it is a jj checkout. For a git
// checkout it is a jj repository of the publisher's own, <PublisherDir>/<owner>/<repo>, over the
// checkout's git store: made on first need with `jj git init --git-repo`, then kept, its working
// copy emptied so it stays small and is never snapshotted, and the store's refs imported before
// each use. No command runs in the checkout and none is given it as a repository: it gets no
// .jj, and its HEAD, index and working tree stay as they are. A checkout of neither is refused.
func (g *gatherer) publisherRepo(ctx context.Context, repo, project string) (string, error) {
	if dispatch.IsJJ(project) {
		return project, nil
	}
	store := filepath.Join(project, ".git")
	if _, err := os.Lstat(store); err != nil {
		return "", &publish.Refusal{Gate: gateProject, Reason: fmt.Sprintf("%s: %s is neither a jj nor a git checkout", repo, project)}
	}
	if g.PublisherDir == "" {
		return "", errors.New("no state directory for the publisher's repository of a git project: set HOME or XDG_STATE_HOME")
	}
	dir := filepath.Join(g.PublisherDir, filepath.FromSlash(repo))
	if !dispatch.IsJJ(dir) {
		if err := os.MkdirAll(filepath.Dir(dir), 0o755); err != nil {
			return "", err
		}
		// init checks the store's HEAD out into dir; the empty working copy it moves to then
		// removes those files. One that fails is removed whole, for the next refresh to make.
		err := signing.Retry(ctx, func() error {
			_, err := g.JJ(ctx, "git", "init", "--git-repo", store, dir)
			if err == nil {
				_, err = g.JJ(ctx, "-R", dir, "new", "root()")
			}
			if err != nil {
				return errors.Join(err, os.RemoveAll(dir))
			}
			return nil
		})
		if err != nil {
			return "", fmt.Errorf("making the publisher's repository %s: %w", dir, err)
		}
	}
	if _, err := g.signingJJ(ctx, "-R", dir, "--ignore-working-copy", "git", "import"); err != nil {
		return "", fmt.Errorf("importing %s into the publisher's repository: %w", store, err)
	}
	return dir, nil
}

// signingJJ runs jj, and once more when a commit it was signing lost the signing agent: a jj
// command that fails so records nothing of its own, so args repeat safely.
func (g *gatherer) signingJJ(ctx context.Context, args ...string) (out []byte, err error) {
	err = signing.Retry(ctx, func() error {
		out, err = g.JJ(ctx, args...)
		return err
	})
	return out, err
}

// fetchRun fetches the bookmarks of ws, a sandboxed run's clone, into pub, the publisher's
// repository of project, as qm/<name>/<bookmark>. A jj project's are fetched as on removal
// (jjFetch). A git project's are fetched with git into the store under refs/heads/qm/<name>/, as
// on removal, imported, and each local bookmark set to its branch's commit: the publisher's
// repository never exports, so a branch the publisher signed and the worker then moved would be
// a conflict on import. Either way, what an earlier fetch of the run left is abandoned first
// (abandonRun).
func (g *gatherer) fetchRun(ctx context.Context, project, pub, ws, name string) error {
	if pub == project {
		return g.jjFetch(ctx, project, ws, name)
	}
	jj := func(args ...string) (string, error) {
		out, err := g.signingJJ(ctx, append([]string{"-R", pub, "--ignore-working-copy"}, args...)...)
		return string(out), err
	}
	if err := g.abandonRun(ctx, pub, name); err != nil {
		return err
	}
	gitDir, err := jj("git", "root")
	if err != nil {
		return err
	}
	gitDir = strings.TrimSpace(gitDir)
	prefix := "refs/heads/" + qmPrefix + name + "/"
	if _, err := g.Git(ctx, append([]string{"--git-dir", gitDir, "fetch", "--no-tags", ws}, gitCloneFetchRefspecs(name)...)...); err != nil {
		return err
	}
	if _, err := jj("git", "import"); err != nil {
		return err
	}
	refs, err := g.Git(ctx, "--git-dir", gitDir, "for-each-ref", "--format=%(refname)%09%(objectname)", prefix)
	if err != nil {
		return err
	}
	for _, line := range strings.Split(string(refs), "\n") {
		ref, id, ok := strings.Cut(line, "\t")
		if !ok || strings.HasPrefix(strings.TrimPrefix(ref, prefix), qmPrefix) {
			continue
		}
		if _, err := jj("bookmark", "set", "--allow-backwards", strings.TrimPrefix(ref, "refs/heads/"), "-r", id); err != nil {
			return err
		}
	}
	return nil
}
