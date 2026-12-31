// Package machinetest is a fake machine for the tests of the packages that take one, its files in
// memory (links followed as a disk follows them) and its programs functions of the test's, and
// [Contract], the table every machine.Machine passes.
package machinetest

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/firefly-engineering/quartermaster/internal/command"
	"github.com/firefly-engineering/quartermaster/internal/rex"
	"github.com/firefly-engineering/quartermaster/worklog/internal/machine"
)

// Program acts out one program of a fake: what it writes, and its exit status.
type Program func(ctx context.Context, c machine.Command) (stdout, stderr []byte, code int)

// Fake is a machine.Machine in memory, safe for parallel use. It has the programs a test gives it,
// and rm, test, cat, head and the sh of package machine's functions as they are run there.
type Fake struct {
	Client rex.Client // its rex server's
	Path   string     // the PATH a command with no environment of its own has
	// Facts is what it says of itself (machine.FactsOf), New's unless a test sets it.
	Facts machine.Facts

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
	return &Fake{programs: programs, Facts: machine.Facts{State: "/home/dev/.local/state", System: "aarch64-darwin"}, files: map[string]file{"/": {mode: fs.ModeDir | 0o755}}}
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
	for at = f.real(at, true); f.files[at].mode == 0; at = path.Dir(at) {
		f.files[at] = file{mode: fs.ModeDir | 0o755}
	}
}

// real is at with the links in it followed, the one at itself too when last. One that leads round in
// a circle is "", where nothing is. f.mu is held.
func (f *Fake) real(at string, last bool) string {
	at = path.Clean(at)
	for range 40 { // about as many as a system follows
		next, linked := f.follow(at, last)
		if !linked {
			return at
		}
		at = next
	}
	return ""
}

// follow is at with the first link in it replaced by its target. f.mu is held.
func (f *Fake) follow(at string, last bool) (string, bool) {
	for i := 1; i <= len(at); i++ {
		if i < len(at) && at[i] != '/' || i == len(at) && !last {
			continue
		}
		x := f.files[at[:i]]
		if x.mode&fs.ModeSymlink == 0 {
			continue
		}
		to := string(x.data)
		if !path.IsAbs(to) {
			to = path.Join(path.Dir(at[:i]), to)
		}
		return path.Join(to, at[i:]), true
	}
	return at, false
}

// File is the file at, and its permissions; ok is false when there is none.
func (f *Fake) File(at string) (data []byte, perm fs.FileMode, ok bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	x, ok := f.files[at]
	return x.data, x.mode.Perm(), ok && x.mode.IsRegular()
}

// Files are the paths of the files under dir, sorted.
func (f *Fake) Files(dir string) (out []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for at, x := range f.files {
		if strings.HasPrefix(at, dir+"/") && !x.mode.IsDir() {
			out = append(out, at)
		}
	}
	slices.Sort(out)
	return out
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
		program = map[string]Program{"rm": f.runRm, "test": f.runTest, "cat": f.runCat, "head": f.runHead, "/bin/sh": f.runScript}[c.Program]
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

// runScript is the sh of package machine's functions, which runs no other script.
func (f *Fake) runScript(_ context.Context, c machine.Command) (stdout, stderr []byte, code int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(c.Args) < 4 && (len(c.Args) < 3 || c.Args[1] != machine.FactsScript) {
		return nil, []byte("machinetest: /bin/sh with no script and argument"), 127
	}
	args := c.Args[3:]
	switch c.Args[1] {
	case machine.MkdirScript:
		if f.mkdir(args[0]); !f.isDir(args[0]) {
			return nil, []byte(args[0] + ": File exists"), 1
		}
	case machine.MkdirInScript:
		return f.runMkdirIn(args)
	case machine.RenameScript:
		return f.runRename(args[0], args[1])
	case machine.ReplaceScript:
		if f.isDir(args[1]) {
			return nil, []byte(args[1] + " is a directory"), 1
		}
		x, there := f.files[f.real(args[0], false)]
		if !there {
			return nil, []byte(args[0] + ": no such file or directory"), 1
		}
		if err := f.put(args[1], x); err != nil {
			return nil, []byte(err.Error()), 1
		}
		delete(f.files, f.real(args[0], false))
	case machine.FactsScript:
		arch, kernel, _ := strings.Cut(f.Facts.System, "-")
		return []byte(f.Facts.State + "\n\n" + kernel + "\n" + arch + "\n"), nil, 0
	case machine.TakeScript:
		return f.runTake(args[0], args[1], args[2], args[5])
	case machine.LookScript:
		for _, at := range args {
			stdout = append(stdout, f.look(at)...)
		}
	case machine.DirsScript:
		dir := f.real(args[0], true)
		for at, x := range f.files {
			if x.mode.IsDir() && at != "/" && path.Dir(at) == dir {
				stdout = append(stdout, path.Base(at)+"\x00"...)
			}
		}
	case machine.RealPathScript:
		if _, there := f.files[f.real(args[0], true)]; !there {
			return nil, nil, machine.ExitMissing
		}
		stdout = []byte(f.real(args[0], true) + "\n")
	case machine.LookPathScript:
		list := f.Path
		if c.Env != nil {
			list = command.PathOf(c.Env)
		}
		for _, dir := range strings.Split(list, ":") {
			at := path.Join(dir, args[0])
			if x := f.files[f.real(at, true)]; path.IsAbs(dir) && x.mode.IsRegular() && x.mode&0o111 != 0 {
				return []byte(at), nil, 0
			}
		}
	default:
		return nil, []byte("machinetest: no program /bin/sh for this script"), 127
	}
	return stdout, nil, 0
}

// runMkdirIn is machine.MkdirInScript. f.mu is held.
func (f *Fake) runMkdirIn(args []string) (_, stderr []byte, code int) {
	mode, err := strconv.ParseUint(args[0], 8, 32)
	if err != nil {
		return nil, []byte(err.Error()), 1
	}
	at := args[1]
	for _, name := range args[2:] {
		at = f.real(path.Join(at, name), false)
		if _, there := f.files[at]; !there {
			if err := f.put(at, file{mode: fs.ModeDir | fs.FileMode(mode)}); err != nil {
				return nil, []byte(err.Error()), 1
			}
		}
		if !f.files[at].mode.IsDir() {
			return nil, []byte(at + " is not a directory"), 1
		}
	}
	return nil, nil, 0
}

// runTake is machine.TakeScript, with nothing to swap a file meanwhile. f.mu is held.
func (f *Fake) runTake(root, dir, name, limit string) (stdout, stderr []byte, code int) {
	most, err := strconv.Atoi(limit)
	if err != nil {
		return nil, []byte(err.Error()), 1
	}
	in := path.Join(f.real(root, true), dir)
	at := path.Join(in, name)
	switch x := f.files[at]; {
	case f.files[in].mode&fs.ModeSymlink != 0, x.mode&fs.ModeSymlink != 0:
		return nil, nil, machine.ExitLink
	case x.mode == 0:
		return nil, nil, machine.ExitMissing
	case !x.mode.IsRegular():
		return nil, nil, machine.ExitNotRegular
	default:
		return x.data[:min(len(x.data), most)], nil, 0
	}
}

// runRename is machine.RenameScript. f.mu is held.
func (f *Fake) runRename(from, to string) (_, stderr []byte, code int) {
	from, to = f.real(from, false), f.real(to, false)
	if _, there := f.files[to]; there {
		return nil, []byte(to + " is there already"), 1
	}
	x, there := f.files[from]
	if !there {
		return nil, []byte(from + ": no such file or directory"), 1
	}
	if err := f.put(to, x); err != nil {
		return nil, []byte(err.Error()), 1
	}
	for at, x := range f.files {
		if rest, under := strings.CutPrefix(at, from+"/"); under {
			f.files[to+"/"+rest] = x
			delete(f.files, at)
		}
	}
	delete(f.files, from)
	return nil, nil, 0
}

// look is machine.LookScript's line for at. f.mu is held.
func (f *Fake) look(at string) string {
	link, kind := "-", "-"
	if f.files[f.real(at, false)].mode&fs.ModeSymlink != 0 {
		link = "l"
	}
	switch x, there := f.files[f.real(at, true)]; {
	case !there:
	case x.mode.IsDir():
		kind = "d"
	case x.mode.IsRegular():
		kind = "f"
	default:
		kind = "o"
	}
	return link + kind + "\n"
}

func (f *Fake) runCat(_ context.Context, c machine.Command) (stdout, stderr []byte, code int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	x := f.files[f.real(c.Args[len(c.Args)-1], true)]
	if !x.mode.IsRegular() || x.mode == 0 {
		return nil, []byte("cat: no such file"), 1
	}
	return x.data, nil, 0
}

// runHead is `head -c <bytes> <path>`.
func (f *Fake) runHead(ctx context.Context, c machine.Command) (stdout, stderr []byte, code int) {
	if len(c.Args) != 3 || c.Args[0] != "-c" {
		return nil, []byte("machinetest: head takes -c, a number and a path"), 127
	}
	most, err := strconv.Atoi(c.Args[1])
	if err != nil {
		return nil, []byte(err.Error()), 1
	}
	stdout, stderr, code = f.runCat(ctx, c)
	return stdout[:min(len(stdout), most)], stderr, code
}

func (f *Fake) runRm(_ context.Context, c machine.Command) (_, stderr []byte, code int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	gone := f.real(c.Args[len(c.Args)-1], false)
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
	if _, there := f.files[f.real(c.Args[len(c.Args)-1], false)]; !there {
		code = 1
	}
	return nil, nil, code
}

// put holds x at, whose directory is there and which is no directory itself. f.mu is held.
func (f *Fake) put(at string, x file) error {
	refused := func(err error) error { return &fs.PathError{Op: "copy", Path: at, Err: err} }
	if !path.IsAbs(at) {
		return refused(errors.New("not an absolute path"))
	}
	at = f.real(at, false)
	switch {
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
	return f.files[f.real(at, true)].mode.IsDir()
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
	x, ok := f.files[f.real(at, false)]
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
