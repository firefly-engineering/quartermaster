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

// RefusedDiff is what rec's run changed in the files the publisher refused, as lines for a terminal,
// at most maxDiffLines of them: none for a run whose refusal names no file. The run's commits come
// from its environment, into a repository made for this alone, so no lock is taken and nothing of
// the project changes. What they hold is hostile: git reads it as data, by the commits the refusal
// was about and with no attributes of the run's, which could hide a file, and every control
// character is replaced (publish.Printable).
func (all Deps) RefusedDiff(ctx context.Context, rec *record.Record) (lines []string, err error) {
	d := all.asRun(rec.WS)
	f := rec.Refusal
	if f == nil || len(f.Paths) == 0 {
		return nil, nil
	}
	for _, id := range []string{f.Base, f.Head} {
		if _, err := hex.DecodeString(id); err != nil || id == "" {
			return nil, fmt.Errorf("the refusal names no commit: %q", id)
		}
	}
	owner, name, run := dispatch.SplitCheckout(rec.WS)
	project := d.Projects.Project(owner + "/" + name).Path
	switch {
	case project == "":
		return nil, errors.New("the project's checkout is not known")
	case d.Git == nil || d.JJ == nil:
		return nil, errors.New("jj and git are needed to read the changes")
	case d.PublisherDir == "":
		return nil, errors.New("no state directory to read the run's commits through: set HOME or XDG_STATE_HOME")
	}
	work := d.collect(dispatch.PlacedOf(rec, rec.WS))
	store, err := work.Store(ctx)
	switch {
	case err != nil:
		return nil, fmt.Errorf("the run's checkout: %w", err)
	case store == environment.Gone:
		return nil, errors.New("the run's checkout is gone")
	}

	// No owner's name starts with a dot, so this is no publisher's repository.
	parent := filepath.Join(d.PublisherDir, ".diff")
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return nil, err
	}
	if err := sweepDiffs(parent); err != nil {
		return nil, err
	}
	repo, err := os.MkdirTemp(parent, run+"-")
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, os.RemoveAll(repo)) }()
	if err := d.borrow(ctx, project, repo); err != nil {
		return nil, err
	}
	if store == environment.Own {
		// Not under refs/heads, where one could be the repository's HEAD, whose attributes git reads.
		if err := work.Fetch(ctx, repo, "+refs/heads/*:refs/run/*"); err != nil {
			return nil, fmt.Errorf("fetching the run's commits: %w", err)
		}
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
		lines = append(lines, fmt.Sprintf("(%d more refused files are not shown)", n))
	}
	return lines, nil
}

// diffKept is how long a repository of RefusedDiff's may be in use: far longer than any read takes.
const diffKept = time.Hour

// sweepDiffs removes from parent the repositories that killed reads left there.
func sweepDiffs(parent string) error {
	left, err := os.ReadDir(parent)
	if err != nil {
		return err
	}
	for _, e := range left {
		i, err := e.Info()
		if err != nil || time.Since(i.ModTime()) < diffKept { // an error: another read removed it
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
