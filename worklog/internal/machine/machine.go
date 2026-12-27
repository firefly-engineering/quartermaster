// Package machine is the place a run happens (ADR 0033), as the few things a run needs of it: a
// command run to its end, a file or a directory put there, a file read back, and rex for its tabs.
// Local is the machine the worklog runs on, Remote one reached through rex and nothing else.
//
// Like every package but main, this one reads neither the environment nor the cwd.
package machine

import (
	"context"
	"errors"
	"io/fs"
	"path/filepath"
	"strings"
	"time"

	"github.com/firefly-engineering/quartermaster/internal/command"
	"github.com/firefly-engineering/quartermaster/internal/rex"
)

// Machine is a place a run happens. Every path is absolute, and on it but for CopyIn's src. It holds
// what Run cannot express; the rest, as MkdirAll and Remove, are functions over it.
type Machine interface {
	// Run runs c to its end, directly with no shell, and returns its standard output, byte for byte.
	// One that exits non-zero returns a *command.ExitError, with its status and both its outputs; one
	// that writes more than its MaxOutput, command.ErrOutput; one that ctx ended, ctx's error, soon
	// after, with what it started killed too, but for what left its process group. Any other error is a
	// command that never ran, or whose outcome is not known; no program of its name is a
	// command.NotFound.
	Run(ctx context.Context, c Command) ([]byte, error)
	// CopyIn copies src, a file or a directory of the main machine, to dst, with its permissions. A
	// src that is a link is followed; one inside a directory stays a link, to a path of m's: a caller
	// whose links name files of the main machine, as a developer's skills do, copies in a staged copy
	// with none. dst's parent is there already; a file at dst is replaced, and a directory, or a
	// link to one, is ErrDirectory. Nothing is at dst until all of src is.
	CopyIn(ctx context.Context, src, dst string) error
	// WriteFile is CopyIn of a file that holds data, with mode perm.
	WriteFile(ctx context.Context, path string, data []byte, perm fs.FileMode) error
	// CopyOut is the file at path, which has at most limit bytes: ErrTooLarge for one with more,
	// ErrNotRegular for anything but a regular file, a link included, and an fs.ErrNotExist for none.
	//
	// It is not for a file an agent can write: a link in place of one of path's directories is
	// followed, so the agent could have any file read. Reading those needs a root nothing is opened
	// outside of, as sandbox's readFile has.
	CopyOut(ctx context.Context, path string, limit int) ([]byte, error)
	// Rex is the client of the machine's rex server, for its tabs.
	Rex() rex.Client
}

// Command is one command to run on a machine.
type Command struct {
	// Program is a path, or a name looked up on the PATH the command runs with.
	Program string
	Args    []string
	// Dir is where it runs; "" is wherever the machine starts a command.
	Dir string
	// Env is its whole environment; nil is the machine's own. A name in it is one a shell can export.
	Env []string
	// Stdin is its standard input; nil is an empty one.
	Stdin []byte
	// MaxOutput is the most bytes kept of each of its outputs; 0 is no limit. A command that writes
	// more is drained, not stopped.
	MaxOutput int
}

// The errors of a copy that is refused: ErrDirectory of one in, the others of one out.
var (
	ErrDirectory  = errors.New("a directory is there")
	ErrTooLarge   = errors.New("larger than allowed")
	ErrNotRegular = errors.New("not a regular file")
)

// MkdirScript is the script of the sh that MkdirAll runs, given the path. The mode of mkdir's -m would
// not be the parents'.
const MkdirScript = `PATH=${PATH:+$PATH:}/usr/bin:/bin; umask g-w,o-w; exec mkdir -p -- "$1"`

// MkdirAll makes the directory path on m, and its parents, unless it is there, none of which others
// than its user can write.
func MkdirAll(ctx context.Context, m Machine, path string) error {
	if err := absolute(path); err != nil {
		return err
	}
	_, err := m.Run(ctx, Command{Program: "/bin/sh", Args: []string{"-c", MkdirScript, "sh", path}})
	return command.Failure("making "+path, nil, err)
}

// Remove removes path from m, with everything in it. A path that is not there is no error.
func Remove(ctx context.Context, m Machine, path string) error {
	_, err := m.Run(ctx, Command{Program: "rm", Args: []string{"-rf", "--", path}})
	return command.Failure("removing "+path, nil, err)
}

// undoWait bounds an Undo.
const undoWait = time.Minute

// Undo is Remove of something half made, done even once ctx has ended, but for no longer than a
// machine that answers needs.
func Undo(ctx context.Context, m Machine, path string) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), undoWait)
	defer cancel()
	return Remove(ctx, m, path)
}

// Exists reports whether anything is at path on m, a link to nothing included.
func Exists(ctx context.Context, m Machine, path string) (bool, error) {
	_, err := m.Run(ctx, Command{Program: "test", Args: []string{"-e", path, "-o", "-L", path}})
	if exit := (*command.ExitError)(nil); errors.As(err, &exit) && exit.Code == 1 {
		return false, nil
	}
	err = command.Failure("looking for "+path, nil, err)
	return err == nil, err
}

// Outcome is what Run returns for c, which wrote stdout and stderr, whole or cut anywhere past c's
// bound, and exited with code.
func Outcome(c Command, stdout, stderr []byte, code int) ([]byte, error) {
	over := c.MaxOutput > 0 && len(stdout) > c.MaxOutput
	if c.MaxOutput > 0 {
		stdout, stderr = stdout[:min(len(stdout), c.MaxOutput)], stderr[:min(len(stderr), c.MaxOutput)]
	}
	switch {
	case code != 0:
		return nil, &command.ExitError{Args: c.Args, Code: code, Stdout: stdout, Stderr: stderr}
	case over:
		return nil, command.ErrOutput
	}
	return stdout, nil
}

// Quote is s as one word of a POSIX shell.
func Quote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// absolute refuses a path that is not absolute, which each machine would read from a place of its own.
func absolute(path string) error {
	if !filepath.IsAbs(path) {
		return &fs.PathError{Op: "use", Path: path, Err: errors.New("not an absolute path")}
	}
	return nil
}

// occupied refuses a copy to dst, where a directory is.
func occupied(dst string) error {
	return &fs.PathError{Op: "copy", Path: dst, Err: ErrDirectory}
}
