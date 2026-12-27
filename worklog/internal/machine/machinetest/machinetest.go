// Package machinetest is a fake machine for the tests of the packages that take one, its files in
// memory and its programs functions of the test's, and Contract, what every machine.Machine does.
package machinetest

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/firefly-engineering/quartermaster/internal/command"
	"github.com/firefly-engineering/quartermaster/internal/rex"
	"github.com/firefly-engineering/quartermaster/worklog/internal/machine"
)

// Program acts out one program of a fake: what it writes, and its exit status.
type Program func(ctx context.Context, c machine.Command) (stdout, stderr []byte, code int)

// Fake is a machine.Machine in memory, safe for parallel use. It has the programs a test gives it,
// and rm, test and the sh of machine.MkdirAll as package machine runs them.
type Fake struct {
	Client rex.Client // its rex server's

	mu       sync.Mutex
	programs map[string]Program
	files    map[string]file
	ran      []machine.Command
}

// file is a file, a directory or a link of a fake, by its mode's type.
type file struct {
	mode fs.FileMode
	data []byte // a link's target
}

var _ machine.Machine = (*Fake)(nil)

// New is a fake with programs, by their name or path, and no file.
func New(programs map[string]Program) *Fake {
	return &Fake{programs: programs, files: map[string]file{"/": {mode: fs.ModeDir | 0o755}}}
}

// Ran are the commands run so far, in order, the ones package machine makes included.
func (f *Fake) Ran() []machine.Command {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.ran)
}

// Mkdir makes the directory at, and its parents.
func (f *Fake) Mkdir(at string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.mkdir(path.Clean(at))
}

func (f *Fake) mkdir(at string) {
	for ; f.files[at].mode == 0; at = path.Dir(at) {
		f.files[at] = file{mode: fs.ModeDir | 0o755}
	}
}

// File is the file at, and its permissions; ok is false when there is none.
func (f *Fake) File(at string) (data []byte, perm fs.FileMode, ok bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	x, ok := f.files[at]
	return x.data, x.mode.Perm(), ok && x.mode.IsRegular()
}

// Run implements machine.Machine.
func (f *Fake) Run(ctx context.Context, c machine.Command) ([]byte, error) {
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	f.mu.Lock()
	f.ran = append(f.ran, c)
	program := f.programs[c.Program]
	if program == nil {
		program = map[string]Program{"rm": f.runRm, "test": f.runTest, "/bin/sh": f.runMkdir}[c.Program]
	}
	noDir := c.Dir != "" && !f.files[path.Clean(c.Dir)].mode.IsDir()
	f.mu.Unlock()
	if program == nil {
		return nil, command.NotFound(c.Program)
	}
	if noDir {
		return nil, errors.New("no directory " + c.Dir + " to run in")
	}
	stdout, stderr, code := program(ctx, c)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return machine.Outcome(c, stdout, stderr, code)
}

// runMkdir is the sh of machine.MkdirAll, which runs no other script.
func (f *Fake) runMkdir(_ context.Context, c machine.Command) (_, stderr []byte, code int) {
	if len(c.Args) != 4 || c.Args[1] != machine.MkdirScript {
		return nil, []byte("machinetest: no program /bin/sh for this script"), 127
	}
	f.Mkdir(c.Args[3])
	return nil, nil, 0
}

func (f *Fake) runRm(_ context.Context, c machine.Command) (_, stderr []byte, code int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	gone := path.Clean(c.Args[len(c.Args)-1])
	for at := range f.files {
		if at == gone || strings.HasPrefix(at, gone+"/") {
			delete(f.files, at)
		}
	}
	return nil, nil, 0
}

func (f *Fake) runTest(_ context.Context, c machine.Command) (_, stderr []byte, code int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.files[path.Clean(c.Args[len(c.Args)-1])].mode == 0 {
		code = 1
	}
	return nil, nil, code
}

// put holds x at, whose directory is there and which is no directory itself. f.mu is held.
func (f *Fake) put(at string, x file) error {
	refused := func(err error) error { return &fs.PathError{Op: "copy", Path: at, Err: err} }
	switch {
	case !path.IsAbs(at):
		return refused(errors.New("not an absolute path"))
	case !f.files[path.Dir(at)].mode.IsDir():
		return refused(fs.ErrNotExist)
	case f.isDir(at):
		return refused(machine.ErrDirectory)
	}
	f.files[at] = x
	return nil
}

// isDir reports whether a directory, or a link to one, is at. f.mu is held.
func (f *Fake) isDir(at string) bool {
	x := f.files[at]
	if x.mode&fs.ModeSymlink != 0 {
		to := string(x.data)
		if !path.IsAbs(to) {
			to = path.Join(path.Dir(at), to)
		}
		x = f.files[path.Clean(to)]
	}
	return x.mode.IsDir()
}

// CopyIn implements machine.Machine.
func (f *Fake) CopyIn(_ context.Context, src, dst string) error {
	src, err := filepath.EvalSymlinks(src)
	if err != nil {
		return err
	}
	fi, err := os.Stat(src)
	if err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if !fi.IsDir() {
		b, err := os.ReadFile(src)
		if err != nil {
			return err
		}
		return f.put(dst, file{mode: fi.Mode(), data: b})
	}
	return filepath.WalkDir(src, func(at string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, at)
		if err != nil {
			return err
		}
		fi, err := d.Info()
		if err != nil {
			return err
		}
		x := file{mode: fi.Mode()}
		switch {
		case fi.Mode().IsRegular():
			x.data, err = os.ReadFile(at)
		case fi.Mode()&fs.ModeSymlink != 0:
			var target string
			target, err = os.Readlink(at)
			x.data = []byte(target)
		}
		if err != nil {
			return err
		}
		return f.put(path.Join(dst, filepath.ToSlash(rel)), x)
	})
}

// WriteFile implements machine.Machine.
func (f *Fake) WriteFile(_ context.Context, at string, data []byte, perm fs.FileMode) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.put(at, file{mode: perm, data: slices.Clone(data)})
}

// CopyOut implements machine.Machine.
func (f *Fake) CopyOut(_ context.Context, at string, limit int) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	x, ok := f.files[at]
	var err error
	switch {
	case !ok:
		err = fs.ErrNotExist
	case !x.mode.IsRegular():
		err = machine.ErrNotRegular
	case len(x.data) > limit:
		err = machine.ErrTooLarge
	default:
		return slices.Clone(x.data), nil
	}
	return nil, &fs.PathError{Op: "copy", Path: at, Err: err}
}

// Rex implements machine.Machine.
func (f *Fake) Rex() rex.Client { return f.Client }
