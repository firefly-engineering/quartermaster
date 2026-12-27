// Package machine is the place a run happens (ADR 0033), as the few things a run needs of it: a
// command run to its end, a file or a directory put there, a file read back, and rex for its tabs.
// Local is the machine the worklog runs on, Remote one reached through rex and nothing else.
//
// Like every package but main, this one reads neither the environment nor the cwd.
package machine

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"strings"
	"time"

	"github.com/firefly-engineering/quartermaster/internal/command"
	"github.com/firefly-engineering/quartermaster/internal/rex"
)

// Machine is a place a run happens. Every path is absolute, and on it but for CopyIn's src.
type Machine interface {
	// Run runs c to its end, directly with no shell, and returns its standard output, byte for byte.
	// One that exits non-zero returns a *command.ExitError, with its status and both its outputs; one
	// that writes more than its MaxOutput, command.ErrOutput; one that ctx ended, ctx's error, soon
	// after, even when something it started still holds its output. One that exited zero, but left
	// files behind that could not be removed, returns its output and a *LeftBehind, which Failure
	// takes for no failure. Any other error is a command that never ran, or whose outcome is not known.
	Run(ctx context.Context, c Command) ([]byte, error)
	// CopyIn copies src, a file or a directory of the main machine, to dst, with its permissions. A
	// src that is a link is followed; one inside a directory stays a link, to a path of m's: a caller
	// whose links name files of the main machine, as a developer's skills do, copies in a staged copy
	// with none. dst's parent is there already; a file at dst is replaced, and dst must be no
	// directory: some machines would put src in it. Nothing is at dst until all of src is.
	CopyIn(ctx context.Context, src, dst string) error
	// MkdirAll makes the directory path, and its parents, unless it is there, none of which others than
	// its user can write.
	MkdirAll(ctx context.Context, path string) error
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

// The errors of a CopyOut that is refused.
var (
	ErrTooLarge   = errors.New("larger than allowed")
	ErrNotRegular = errors.New("not a regular file")
)

// NotFound is a program, by name, that the machine does not have.
type NotFound string

func (n NotFound) Error() string { return string(n) + " not found on PATH" }

// LeftBehind is what is wrong after a command that ran to its end and exited zero, when only removing
// the files it was run with failed. Its work is done: a caller neither undoes nor repeats it.
type LeftBehind struct{ Err error }

func (l *LeftBehind) Error() string { return l.Err.Error() }

// Unwrap is why the files are still there.
func (l *LeftBehind) Unwrap() error { return l.Err }

// Remove removes path from m, with everything in it. A path that is not there is no error.
func Remove(ctx context.Context, m Machine, path string) error {
	_, err := m.Run(ctx, Command{Program: "rm", Args: []string{"-rf", "--", path}})
	return Failure("removing "+path, nil, err)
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
	err = Failure("looking for "+path, nil, err)
	return err == nil, err
}

// Failure is err, of a Run of the program called what, said with the first of its arguments and what
// it wrote; nil when err is nil, or a *LeftBehind alone, whose command did what it was run for.
func Failure(what string, args []string, err error) error {
	if _, done := err.(*LeftBehind); done { // not errors.As: joined to another, it is a failure
		return nil
	}
	if exit := (*command.ExitError)(nil); errors.As(err, &exit) {
		return fmt.Errorf("%s: %s", strings.Join(append([]string{what}, args...), " "), exit.Message())
	}
	if missing := NotFound(""); err == nil || errors.As(err, &missing) {
		return err
	}
	return fmt.Errorf("%s: %w", what, err)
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
		return &fs.PathError{Op: "copy", Path: path, Err: errors.New("not an absolute path")}
	}
	return nil
}
