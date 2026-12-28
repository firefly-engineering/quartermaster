package sandbox

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/firefly-engineering/quartermaster/internal/command"
	"github.com/firefly-engineering/quartermaster/worklog/internal/checkout"
	"github.com/firefly-engineering/quartermaster/worklog/internal/environment"
	"github.com/firefly-engineering/quartermaster/worklog/internal/publish"
)

// collected is the work of the run in c, a checkout on the host, as an environment.Collected.
//
// The checkout is the worker's: its repository may hold any config, hooks or fsmonitor command,
// which git or jj run with it as their repository or cwd. So neither ever is: git only fetches from
// it and lists its refs, by its path, which git's upload-pack, meant for untrusted repositories,
// serves without running any of them.
type collected struct {
	b boundary
	c environment.Checkout
}

// elsewhere is the work of a run on another machine: none of it can be read yet, and what this disk has
// at its paths is not it.
type elsewhere struct{}

// Store implements environment.Collected.
func (elsewhere) Store(context.Context) (environment.Store, error) {
	return environment.Gone, errElsewhere
}

// Awake implements environment.Collected.
func (elsewhere) Awake(context.Context) (bool, error) { return false, errElsewhere }

// Idle implements environment.Collected.
func (elsewhere) Idle(context.Context) (bool, error) { return false, errElsewhere }

// Rested implements environment.Collected.
func (elsewhere) Rested(context.Context) (bool, error) { return false, errElsewhere }

// Branches implements environment.Collected.
func (elsewhere) Branches(context.Context) ([]string, error) { return nil, errElsewhere }

// Fetch implements environment.Collected.
func (elsewhere) Fetch(context.Context, string, ...string) error { return errElsewhere }

// File implements environment.Collected.
func (elsewhere) File(context.Context, environment.File, int) ([]byte, error) {
	return nil, errElsewhere
}

// Store implements environment.Collected.
func (w collected) Store(context.Context) (environment.Store, error) {
	switch _, err := os.Lstat(w.c.Path); {
	case errors.Is(err, fs.ErrNotExist):
		return environment.Gone, nil
	case err != nil:
		return environment.Gone, err
	case checkout.IsClone(w.c.Path):
		return environment.Own, nil
	}
	return environment.Shared, nil
}

// Awake implements environment.Collected: the work is files on the host.
func (collected) Awake(context.Context) (bool, error) { return true, nil }

// Idle implements environment.Collected: it does not look.
func (collected) Idle(context.Context) (bool, error) { return false, nil }

// Rested implements environment.Collected: Rest stops nothing.
func (collected) Rested(context.Context) (bool, error) { return false, nil }

// Branches implements environment.Collected, with `git ls-remote --heads` run in the project's main
// checkout. A jj clone is colocated, so its bookmarks are the branches under refs/heads.
func (w collected) Branches(ctx context.Context) ([]string, error) {
	if w.b.p.Host.Git == nil {
		return nil, errors.New("git is not available")
	}
	project := w.b.cfg.Projects.Project(w.c.Repo).Path
	if project == "" {
		return nil, errors.New("the project's checkout is not known")
	}
	out, err := w.b.p.Host.Git(ctx, "", "-C", project, "ls-remote", "--heads", w.c.Path)
	if err != nil {
		return nil, errors.New("its clone's bookmarks could not be listed")
	}
	var names []string
	for l := range strings.Lines(string(out)) {
		if _, ref, ok := strings.Cut(strings.TrimSuffix(l, "\n"), "\t"); ok {
			if name, ok := strings.CutPrefix(ref, "refs/heads/"); ok {
				names = append(names, name)
			}
		}
	}
	return names, nil
}

// Fetch implements environment.Collected.
func (w collected) Fetch(ctx context.Context, gitDir string, refspecs ...string) error {
	if w.b.p.Host.Git == nil {
		return errors.New("git is not available")
	}
	_, err := w.b.p.Host.Git(ctx, "", append([]string{"--git-dir", gitDir, "fetch", "--no-tags", w.c.Path}, refspecs...)...)
	if exit := (*command.ExitError)(nil); errors.As(err, &exit) {
		return errors.New("git fetch: " + exit.Message())
	}
	return err
}

// File implements environment.Collected: the report from the checkout's working directory, never
// from a commit, and the recommendations from the reviewer's directory.
func (w collected) File(_ context.Context, f environment.File, limit int) ([]byte, error) {
	switch f {
	case environment.Report:
		return readFile(w.c.Path, publish.ReportFile, limit)
	case environment.Recommendations:
		if w.b.p.Dir == "" {
			return nil, environment.ErrNoReviewer
		}
		review := ReviewDir(w.b.p.Dir, w.c.Repo, w.c.Name)
		return readFile(filepath.Dir(review), filepath.Join(filepath.Base(review), publish.RecommendationsFile), limit)
	}
	return nil, fmt.Errorf("no file %d", f)
}

// readFile reads the file rel in dir, which an agent wrote, as environment.Collected.File says: a
// regular file of at most limit bytes, no symlink, nor in a directory that is one, so the agent
// cannot have another file read. dir itself is the worklog's to name.
func readFile(dir, rel string, limit int) (data []byte, err error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()
	if fi, err := root.Lstat(filepath.Dir(rel)); err != nil {
		return nil, err
	} else if fi.Mode()&fs.ModeSymlink != 0 {
		return nil, environment.Symlink
	}
	if fi, err := root.Lstat(rel); err != nil {
		return nil, err
	} else if fi.Mode()&fs.ModeSymlink != 0 {
		return nil, environment.Symlink
	} else if !fi.Mode().IsRegular() {
		return nil, environment.NotRegular
	}
	return readIn(root, rel, limit)
}

// readIn reads the file rel in root, checked already. The agent may have put another in its place
// since, or a link in its directory's: root opens nothing outside itself, what is opened is checked
// again, and a FIFO is not waited on.
func readIn(root *os.Root, rel string, limit int) ([]byte, error) {
	f, err := root.OpenFile(rel, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if at := (*fs.PathError)(nil); errors.As(err, &at) { // said as os.Open says it, with the whole path
		return nil, &fs.PathError{Op: "open", Path: filepath.Join(root.Name(), rel), Err: at.Err}
	}
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	if fi, err := f.Stat(); err != nil {
		return nil, err
	} else if !fi.Mode().IsRegular() {
		return nil, environment.NotRegular
	}
	data, err := io.ReadAll(io.LimitReader(f, int64(limit)+1))
	if err != nil {
		return nil, err
	}
	if len(data) > limit {
		return nil, environment.TooLarge
	}
	return data, nil
}
