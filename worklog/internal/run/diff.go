package run

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode"

	"github.com/firefly-engineering/quartermaster/worklog/internal/dispatch"
	"github.com/firefly-engineering/quartermaster/worklog/internal/environment"
	"github.com/firefly-engineering/quartermaster/worklog/internal/publish"
	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
)

// The most of a diff that is shown.
const (
	maxDiffLines = 200
	maxDiffLine  = 300 // characters of one line
	// maxDiffFile is the size past which git says only that a file differs, so that one of any size
	// can be asked about.
	maxDiffFile = "1m"
)

// stoppedRun is a run the publisher stopped, whose commits are read through a repository made for that
// alone: no lock of the project's is taken and nothing of it changes.
type stoppedRun struct {
	under
	project   string // the project's checkout
	name      string // the run's
	work      environment.Collected
	store     environment.Store
	base, top string // the commits its change lies between
}

// toRead is the run of rec, whose refusal names its commits and whose checkout is there.
func (all Deps) toRead(ctx context.Context, rec *record.Record) (stoppedRun, error) {
	d := all.asRun(rec.WS)
	f := rec.Refusal
	if f == nil {
		return stoppedRun{}, fmt.Errorf("its record is from before it kept which commits were stopped: `worklog publish %s` judges it again, and it can be reviewed then", rec.ID)
	}
	if err := commitIDs(f.Base, f.Head); err != nil {
		return stoppedRun{}, fmt.Errorf("the refusal %w", err)
	}
	owner, name, run := dispatch.SplitCheckout(rec.WS)
	project := d.Projects.Project(owner + "/" + name).Path
	switch {
	case project == "":
		return stoppedRun{}, errors.New("the project's checkout is not known")
	case d.Git == nil || d.JJ == nil:
		return stoppedRun{}, errors.New("jj and git are needed to read the changes")
	case d.PublisherDir == "":
		return stoppedRun{}, errors.New("no state directory to read the run's commits through: set HOME or XDG_STATE_HOME")
	}
	work := d.collect(dispatch.PlacedOf(rec, rec.WS))
	store, err := work.Store(ctx)
	switch {
	case err != nil:
		return stoppedRun{}, fmt.Errorf("the run's checkout: %w", err)
	case store == environment.Gone:
		return stoppedRun{}, errors.New("the run's checkout is gone")
	}
	return stoppedRun{under: d, project: project, name: run, work: work, store: store, base: f.Base, top: f.Head}, nil
}

// commitIDs is an error when one of ids, which a record names and git is given, is no commit id.
func commitIDs(ids ...string) error {
	for _, id := range ids {
		if _, err := hex.DecodeString(id); err != nil || id == "" {
			return fmt.Errorf("names no commit: %q", id)
		}
	}
	return nil
}

// into makes gitDir a bare repository that has the run's commits, wherever the run is.
func (r stoppedRun) into(ctx context.Context, gitDir string) error {
	if err := r.borrow(ctx, r.project, gitDir); err != nil {
		return err
	}
	if r.store == environment.Own {
		// Not under refs/heads, where one could be the repository's HEAD, whose attributes git reads.
		if err := r.work.Fetch(ctx, gitDir, "+refs/heads/*:refs/run/*"); err != nil {
			return fmt.Errorf("fetching the run's commits: %w", err)
		}
	}
	return nil
}

// RefusedDiff is what rec's run changed in the files the publisher refused, as lines for a terminal,
// at most maxDiffLines of them: none for a run whose refusal names no file. What its commits hold is
// hostile: git reads it as data, by the commits the refusal was about and with no attributes of the
// run's, which could hide a file, and every control character is replaced (publish.Printable).
func (all Deps) RefusedDiff(ctx context.Context, rec *record.Record) (lines []string, err error) {
	f := rec.Refusal
	if f == nil || len(f.Paths) == 0 {
		return nil, nil
	}
	d, err := all.toRead(ctx, rec)
	if err != nil {
		return nil, err
	}
	// No owner's name starts with a dot, so this is no publisher's repository.
	parent := filepath.Join(d.PublisherDir, ".diff")
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return nil, err
	}
	if err := sweep(parent, diffKept); err != nil {
		return nil, err
	}
	repo, err := os.MkdirTemp(parent, d.name+"-")
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, os.RemoveAll(repo)) }()
	if err := d.into(ctx, repo); err != nil {
		return nil, err
	}
	args := []string{"--git-dir", repo, "--literal-pathspecs", "-c", "core.bigFileThreshold=" + maxDiffFile, "diff", "--no-ext-diff", "--no-textconv", "--no-color",
		"--no-renames", "--submodule=short", f.Base, f.Head, "--"}
	for _, c := range f.Paths {
		args = append(args, c.Path)
	}
	out, err := d.Git(ctx, args...)
	if err != nil {
		return nil, fmt.Errorf("reading the changes: %w", err)
	}
	if len(out) == 0 {
		return nil, errors.New("git finds no change in the files the refusal names")
	}
	lines = diffLines(string(out))
	for _, c := range f.Paths {
		if strings.ContainsRune(c.Path, unicode.ReplacementChar) { // the record keeps no other name
			lines = append(lines, "(the name of "+publish.Printable(c.Path)+" is not text: its changes may be missing here)")
		}
	}
	if n := f.Count - len(f.Paths); n > 0 {
		lines = append(lines, fmt.Sprintf("(%d more files it was stopped for are not shown)", n))
	}
	return lines, nil
}

// diffKept is how long a repository of RefusedDiff's may be in use: far longer than any read takes.
const diffKept = time.Hour

// sweep removes from parent what killed reads left there, untouched for the time kept.
func sweep(parent string, kept time.Duration) error {
	left, err := os.ReadDir(parent)
	if err != nil {
		return err
	}
	for _, e := range left {
		i, err := e.Info()
		if err != nil || time.Since(i.ModTime()) < kept { // an error: another read removed it
			continue
		}
		if err := os.RemoveAll(filepath.Join(parent, e.Name())); err != nil {
			return err
		}
	}
	return nil
}

// diffLines is diff as RefusedDiff gives it.
func diffLines(diff string) (out []string) {
	all := strings.Split(strings.TrimSuffix(diff, "\n"), "\n")
	for _, l := range all[:min(len(all), maxDiffLines)] {
		out = append(out, publish.Printable(clip(strings.ReplaceAll(l, "\t", "    "), maxDiffLine)))
	}
	if n := len(all) - len(out); n > 0 {
		out = append(out, fmt.Sprintf("(%d more lines are not shown)", n))
	}
	return out
}
