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
)

// ReviewCopy is a repository to read a stopped run's whole change in, with a git viewer.
type ReviewCopy struct {
	Dir   string // the viewer's working directory
	Range string // the run's commits, from trunk to its top, as git names a range
	close func() error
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
	return c, nil
}
