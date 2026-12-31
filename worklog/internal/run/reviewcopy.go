package run

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/firefly-engineering/quartermaster/worklog/internal/filelock"
	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
	"github.com/firefly-engineering/quartermaster/worklog/internal/runlog"
)

// ReviewCopy is a repository to read a stopped run's whole change in, with a git viewer.
type ReviewCopy struct {
	Dir   string // the viewer's working directory
	Range string // the run's commits, from trunk to its top, as git names a range
	// Since is, for a run the developer reviewed before (record.AgentRun.DevReview), the range of what its
	// change became since, "" when that is nothing. SinceErr is why it could not be had.
	Since    string
	SinceErr error
	close    func() error
}

// Close removes the copy.
func (c ReviewCopy) Close() error {
	if c.close == nil {
		return nil
	}
	return c.close()
}

const (
	// copyKept is how long a copy may be in use: longer than a review stays open.
	copyKept = 7 * 24 * time.Hour
	// copyWait is how long a copy in use is waited for, before the review is said to be open already.
	copyWait = time.Second
)

// ReviewCopy makes the repository rec's stopped run is reviewed in. The run's commits come from its
// environment, a guest or another machine included, since the project's checkout may have none of them.
// It has no working tree, no index and no HEAD, so no file or attribute of the run's, which is hostile,
// applies to what the viewer shows. Its path is the same for the same change: a viewer that keeps
// comments by path finds those of a review that did not get through. Only one is open at a time.
func (all Deps) ReviewCopy(ctx context.Context, rec *record.Record) (c ReviewCopy, err error) {
	d, err := all.toRead(ctx, rec)
	if err != nil {
		return c, err
	}
	// As .diff, this is no publisher's repository.
	parent := filepath.Join(d.PublisherDir, ".review")
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return c, err
	}
	if err := sweep(parent, copyKept); err != nil {
		return c, err
	}
	c.Dir = filepath.Join(parent, rec.ID+"-"+d.base[:min(len(d.base), 12)]+"-"+d.top[:min(len(d.top), 12)])
	c.Range = d.base + ".." + d.top
	wait, cancel := context.WithTimeout(ctx, copyWait)
	defer cancel()
	release, err := filelock.Lock(wait, c.Dir+".lock")
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
			err = fmt.Errorf("%s is being reviewed already, in another tab", rec.ID)
		}
		return ReviewCopy{}, err
	}
	// A sweep leaves what is in use alone by its time, which taking the lock does not set.
	now := time.Now()
	if err := os.Chtimes(c.Dir+".lock", now, now); err != nil {
		release()
		return ReviewCopy{}, err
	}
	c.close = func() error {
		defer release()
		return os.RemoveAll(c.Dir)
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, c.close())
			c = ReviewCopy{}
		}
	}()
	if err := os.RemoveAll(c.Dir); err != nil { // a killed review's
		return c, err
	}
	gitDir := filepath.Join(c.Dir, ".git")
	if err := os.MkdirAll(c.Dir, 0o755); err != nil {
		return c, err
	}
	if err := d.into(ctx, gitDir); err != nil {
		return c, err
	}
	// borrow's is bare, which a viewer may refuse.
	if _, err := d.Git(ctx, "--git-dir", gitDir, "config", "core.bare", "false"); err != nil {
		return c, err
	}
	out, err := d.Git(ctx, "--git-dir", gitDir, "rev-list", "--count", c.Range)
	if err != nil {
		return c, fmt.Errorf("the run's commits cannot be read: %w", err)
	}
	if strings.TrimSpace(string(out)) == "0" {
		return c, errors.New("the run has no commit to review")
	}
	if rec.DevReview != nil {
		c.Since, c.SinceErr = d.since(ctx, gitDir, rec.DevReview)
	}
	return c, nil
}

// since is the range, in the copy at gitDir, of what the run's change became since rv read it, "" when it
// is the same. A worker may have rewritten its commits, so no range of theirs says that: it is a commit made
// here, the run's top tree on what was read. Of a run rebased since, what was read is first brought onto
// its new base, so that trunk's own changes are not shown as the run's.
func (r stoppedRun) since(ctx context.Context, gitDir string, rv *runlog.DevReview) (string, error) {
	if rv.Head == r.top {
		return "", nil
	}
	if err := commitIDs(rv.Base, rv.Head); err != nil {
		return "", fmt.Errorf("the last review %w", err)
	}
	git := func(args ...string) (string, error) {
		out, err := r.Git(ctx, append([]string{"--git-dir", gitDir}, args...)...)
		return strings.TrimSpace(string(out)), err
	}
	// commit makes a commit that is the same at each review, as a viewer may keep comments by its id.
	commit := func(tree, parent, message string) (string, error) {
		const by = "quartermaster <quartermaster@localhost> 0 +0000"
		file := filepath.Join(gitDir, "quartermaster-commit")
		text := fmt.Sprintf("tree %s\nparent %s\nauthor %s\ncommitter %s\n\n%s\n", tree, parent, by, by, message)
		if err := os.WriteFile(file, []byte(text), 0o644); err != nil {
			return "", err
		}
		return git("hash-object", "-t", "commit", "-w", file)
	}
	before := rv.Head
	was, err := git("rev-parse", "--verify", "--quiet", before+"^{tree}")
	if err != nil {
		return "", fmt.Errorf("the commits of the last review are gone: %w", err)
	}
	if rv.Base != r.base {
		if was, err = git("merge-tree", "--write-tree", "--merge-base="+rv.Base, r.base, rv.Head); err != nil {
			return "", fmt.Errorf("the run was rebased since, and what was reviewed does not go onto its new base: %s", firstLine(err.Error()))
		}
		if before, err = commit(was, r.base, "The change as it was reviewed, on its new base"); err != nil {
			return "", err
		}
	}
	now, err := git("rev-parse", "--verify", "--quiet", r.top+"^{tree}")
	if err != nil || now == was {
		return "", err
	}
	after, err := commit(now, before, "What changed since the last review")
	if err != nil {
		return "", err
	}
	return before + ".." + after, nil
}
