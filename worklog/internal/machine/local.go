package machine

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
	"time"

	"github.com/firefly-engineering/quartermaster/internal/command"
	"github.com/firefly-engineering/quartermaster/internal/rex"
	"github.com/firefly-engineering/quartermaster/worklog/internal/hosttools"
)

// Local is the machine the worklog runs on, with host's programs and their environment.
func Local(host hosttools.Tools) Machine { return local{host} }

type local struct{ host hosttools.Tools }

// systemPath is where a program is looked up after PATH, so a narrow one still has rm and test.
var systemPath = []string{"/usr/bin", "/bin"}

// Run implements Machine. jj, git and gh are host's own clients, which take no more than a
// directory and arguments: one with an environment, an input or a bound is refused, as the program
// of that name on PATH may be another than the client's.
func (l local) Run(ctx context.Context, c Command) ([]byte, error) {
	type result struct {
		out []byte
		err error
	}
	done := make(chan result, 1)
	go func() {
		out, err := l.run(ctx, c)
		done <- result{out, err}
	}()
	var r result
	select {
	case r = <-done:
	case <-ctx.Done():
		// The command is killed, but what it started may hold its output for as long as it likes. A
		// command.Call's WaitDelay would not do: it also fails a command that ended well and left
		// such a process, and the host's own clients have none.
		select {
		case r = <-done:
		case <-time.After(killWait):
			return nil, ctx.Err()
		}
	}
	if r.err != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return r.out, r.err
}

// killWait is how long a command whose time is over has to end once killed.
const killWait = 500 * time.Millisecond

func (l local) run(ctx context.Context, c Command) ([]byte, error) {
	if own, ok := map[string]hosttools.Exec{"jj": l.host.JJ, "git": l.host.Git, "gh": l.host.GH}[c.Program]; ok {
		if own == nil {
			return nil, NotFound(c.Program)
		}
		if c.Env != nil || c.Stdin != nil || c.MaxOutput != 0 {
			return nil, fmt.Errorf("%s runs as the host's own client, which takes no environment, input or bound", c.Program)
		}
		return own(ctx, c.Dir, c.Args...)
	}
	env := c.Env
	if env == nil {
		env = l.host.Env
	}
	path, err := lookUp(c.Program, env)
	if err != nil {
		return nil, err
	}
	return command.Call{Path: path, Dir: c.Dir, Env: env, Args: c.Args, Stdin: c.Stdin, MaxOutput: c.MaxOutput}.Run(ctx)
}

// lookUp is program when it is a path, else the first executable of that name on env's PATH, whose
// relative directories are skipped, then on systemPath.
func lookUp(program string, env []string) (string, error) {
	if strings.ContainsRune(program, filepath.Separator) {
		return program, nil
	}
	for _, dir := range append(filepath.SplitList(pathOf(env)), systemPath...) {
		p := filepath.Join(dir, program)
		if fi, err := os.Stat(p); filepath.IsAbs(dir) && err == nil && !fi.IsDir() && fi.Mode()&0o111 != 0 {
			return p, nil
		}
	}
	return "", NotFound(program)
}

// pathOf is env's PATH, the last one set.
func pathOf(env []string) string {
	path := ""
	for _, kv := range env {
		if v, ok := strings.CutPrefix(kv, "PATH="); ok {
			path = v
		}
	}
	return path
}

// CopyIn implements Machine.
func (l local) CopyIn(_ context.Context, src, dst string) (err error) {
	if err := errors.Join(absolute(src), absolute(dst)); err != nil {
		return err
	}
	fi, err := os.Stat(src)
	if err != nil {
		return err
	}
	if fi.Mode().IsRegular() {
		b, err := os.ReadFile(src)
		if err != nil {
			return err
		}
		return ReplaceFile(dst, b, fi.Mode().Perm())
	}
	if !fi.IsDir() {
		return &fs.PathError{Op: "copy", Path: src, Err: ErrNotRegular}
	}
	tmp, err := os.MkdirTemp(filepath.Dir(dst), "."+filepath.Base(dst)+".*")
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, removeTree(tmp)) }()
	whole := filepath.Join(tmp, "copy")
	// Its own mode comes last: a directory that is read-only cannot be moved to another parent.
	if err := copyDir(src, whole, 0o700); err != nil {
		return err
	}
	if err := os.Rename(whole, dst); err != nil {
		return err
	}
	return os.Chmod(dst, fi.Mode().Perm())
}

// removeTree is os.RemoveAll of dir, the read-only directories in it included.
func removeTree(dir string) error {
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || !d.IsDir() {
			return err
		}
		return os.Chmod(path, 0o700) // before it is read, and what is in it removed
	})
	return errors.Join(err, os.RemoveAll(dir))
}

// copyDir copies the directory src to dst, which it makes with mode perm. What is no file, directory
// or link in it is skipped.
func copyDir(src, dst string, perm fs.FileMode) error {
	if err := os.Mkdir(dst, 0o700); err != nil {
		return err
	}
	entries, err := os.ReadDir(src)
	if err != nil {
		return err
	}
	for _, e := range entries {
		from, to := filepath.Join(src, e.Name()), filepath.Join(dst, e.Name())
		fi, err := e.Info()
		if err != nil {
			return err
		}
		switch {
		case fi.IsDir():
			err = copyDir(from, to, fi.Mode().Perm())
		case fi.Mode()&fs.ModeSymlink != 0:
			var target string
			if target, err = os.Readlink(from); err == nil {
				err = os.Symlink(target, to)
			}
		case fi.Mode().IsRegular():
			var b []byte
			if b, err = os.ReadFile(from); err == nil {
				err = ReplaceFile(to, b, fi.Mode().Perm())
			}
		}
		if err != nil {
			return err
		}
	}
	return os.Chmod(dst, perm)
}

// MkdirAll implements Machine.
func (l local) MkdirAll(_ context.Context, path string) error { return os.MkdirAll(path, 0o755) }

// WriteFile implements Machine.
func (l local) WriteFile(_ context.Context, path string, data []byte, perm fs.FileMode) error {
	if err := absolute(path); err != nil {
		return err
	}
	return ReplaceFile(path, data, perm)
}

// ReplaceFile writes b to path on this machine through a temporary file renamed into place, with
// mode perm, so a read-only file can be written again.
func ReplaceFile(path string, b []byte, perm fs.FileMode) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(tmp.Name()) }() // gone once renamed
	if _, err := tmp.Write(b); err != nil {
		return errors.Join(err, tmp.Close())
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmp.Name(), perm); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// CopyOut implements Machine.
func (l local) CopyOut(_ context.Context, path string, limit int) ([]byte, error) {
	refused := func(err error) error { return &fs.PathError{Op: "copy", Path: path, Err: err} }
	if err := absolute(path); err != nil {
		return nil, err
	}
	if fi, err := os.Lstat(path); err != nil {
		return nil, err
	} else if !fi.Mode().IsRegular() {
		return nil, refused(ErrNotRegular)
	}
	// Another may have taken its place since: no link is followed, and a FIFO is not waited on.
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	if fi, err := f.Stat(); err != nil {
		return nil, err
	} else if !fi.Mode().IsRegular() {
		return nil, refused(ErrNotRegular)
	}
	b, err := io.ReadAll(io.LimitReader(f, int64(limit)+1))
	if err != nil {
		return nil, err
	}
	if len(b) > limit {
		return nil, refused(ErrTooLarge)
	}
	return b, nil
}

// Rex implements Machine.
func (l local) Rex() rex.Client { return l.host.Rex }
