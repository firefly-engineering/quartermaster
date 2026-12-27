// Package command runs an external executable directly, with no shell and with injected env and
// dir, for rex's client, the tracker's gh (through internal/tracker), dispatch's jj and git, and
// a Linear workspace's `api_key_command`.
//
// [Call] adds a standard input and bounds on the output and the wait (for internal/decision), a
// session of its own with no terminal (for `worklog dash`), and a process group of its own killed
// whole (for worklog/internal/machine). [LookPath], [NotFound] and [Failure] are the one lookup
// of a program on an environment's `PATH` and the one wording of a program that is not there or
// failed.
//
// Like every package but main, this one reads neither the environment nor the cwd: the caller
// gives the path, the directory and the whole environment.
package command

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// Run runs the executable at path with args, in dir ("" for this process's), and with env as
// its whole environment, and returns its standard output. A nil env is an empty one, never this
// process's. A run that exits non-zero returns an *ExitError; one that never started (path
// absent, dir missing) returns exec's error. A path with no separator, as "" or "gh", is
// refused rather than looked up on this process's PATH. Each caller names the call in its own
// error text.
func Run(ctx context.Context, path, dir string, env, args []string) ([]byte, error) {
	return Call{Path: path, Dir: dir, Env: env, Args: args}.Run(ctx)
}

// ErrOutput is a run that wrote more than its MaxOutput.
var ErrOutput = errors.New("wrote more output than allowed")

// Call is a run with more to it than Run's: its zero options are Run.
type Call struct {
	Path, Dir string
	Env, Args []string
	// Stdin is the child's standard input; nil is an empty one. A child need not read it.
	Stdin []byte
	// WaitDelay bounds how long the run waits, once the context ends or the child exits, for a
	// descendant that still holds its output; 0 waits for as long as it does.
	WaitDelay time.Duration
	// Detached runs the child in a session of its own: it has no terminal to read, write or prompt
	// on, and a signal of this process's terminal does not reach it.
	Detached bool
	// Group runs the child in a process group of its own, all of which is killed when the context ends,
	// what the child started included, so that none of it goes on writing. Only what moved to another
	// group or session gets away. Like a Detached child's, it gets no signal of this process's terminal.
	Group bool
	// MaxOutput is the most bytes read of each output stream; 0 is no limit. A run that writes
	// more to standard output returns ErrOutput; standard error is cut there.
	MaxOutput int
}

// Run runs c as the function Run does.
func (c Call) Run(ctx context.Context) ([]byte, error) {
	if err := c.check(); err != nil {
		return nil, err
	}
	cmd := exec.CommandContext(ctx, c.Path, c.Args...)
	c.place(cmd)
	if c.Stdin != nil {
		cmd.Stdin = bytes.NewReader(c.Stdin)
	}
	cmd.WaitDelay = c.WaitDelay
	// One that leads a session leads a group too, and may not move to another.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: c.Detached, Setpgid: c.Group && !c.Detached}
	stdout, stderr := output{max: c.MaxOutput}, output{max: c.MaxOutput}
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := c.run(ctx, cmd)
	if exit := (*exec.ExitError)(nil); errors.As(err, &exit) {
		return nil, &ExitError{Args: c.Args, Code: status(exit), Stderr: stderr.b.Bytes(), Stdout: stdout.b.Bytes()}
	}
	if err != nil {
		return nil, err
	}
	if stdout.over {
		return nil, ErrOutput
	}
	return stdout.b.Bytes(), nil
}

// run runs cmd, c's, to its end.
func (c Call) run(ctx context.Context, cmd *exec.Cmd) error {
	if !c.Group {
		return cmd.Run()
	}
	kill := func() error {
		if err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); !errors.Is(err, syscall.ESRCH) {
			return err
		}
		return os.ErrProcessDone
	}
	cmd.Cancel = kill
	if err := cmd.Start(); err != nil {
		return err
	}
	// Cancel is not called once the child has exited, though what it started may still hold its output.
	defer context.AfterFunc(ctx, func() { _ = kill() })()
	return cmd.Wait()
}

// Detach starts c in a session of its own, so it outlives this process and its terminal, and returns
// at once. What it writes goes to the file log, made anew. exited gives its end once, nil or as Run's
// error, whose text is the log's end, and is closed. Only Path, Dir, Env and Args are used.
func (c Call) Detach(log string) (exited <-chan error, err error) {
	if err := c.check(); err != nil {
		return nil, err
	}
	out, err := os.Create(log)
	if err != nil {
		return nil, err
	}
	defer func() { _ = out.Close() }() // the child has its own
	cmd := exec.Command(c.Path, c.Args...)
	c.place(cmd)
	cmd.Stdout, cmd.Stderr = out, out
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	end := make(chan error, 1)
	go func() {
		defer close(end)
		err := cmd.Wait()
		if exit := (*exec.ExitError)(nil); errors.As(err, &exit) {
			said, _ := os.ReadFile(log)
			err = &ExitError{Args: c.Args, Code: status(exit), Stderr: said[max(0, len(said)-logEnd):]}
		}
		end <- err
	}()
	return end, nil
}

// logEnd is how much of a detached run's log its error holds.
const logEnd = 4 << 10

func (c Call) check() error {
	if !strings.ContainsRune(c.Path, filepath.Separator) {
		return fmt.Errorf("%q is not a path: nothing is looked up on PATH", c.Path)
	}
	return nil
}

// place gives cmd c's directory and environment.
func (c Call) place(cmd *exec.Cmd) {
	cmd.Dir, cmd.Env = c.Dir, c.Env
	if cmd.Env == nil {
		cmd.Env = []string{} // nil would hand the child this process's environment
	}
}

// NotFound is a program, by name, that is not on the PATH it was looked up on.
type NotFound string

func (n NotFound) Error() string { return string(n) + " not found on PATH" }

// LookPath is the path of program: itself when it holds a slash, else the first executable of that
// name in the directories of env's PATH, then in the ones of after. Relative directories are skipped.
// None is a NotFound.
func LookPath(program string, env []string, after ...string) (string, error) {
	if strings.ContainsRune(program, filepath.Separator) {
		return program, nil
	}
	for _, dir := range append(filepath.SplitList(PathOf(env)), after...) {
		if !filepath.IsAbs(dir) {
			continue
		}
		p := filepath.Join(dir, program)
		if fi, err := os.Stat(p); err == nil && !fi.IsDir() && fi.Mode()&0o111 != 0 {
			return p, nil
		}
	}
	return "", NotFound(program)
}

// PathOf is env's PATH, the last one set.
func PathOf(env []string) string {
	path := ""
	for _, kv := range env {
		if v, ok := strings.CutPrefix(kv, "PATH="); ok {
			path = v
		}
	}
	return path
}

// Failure is err, of a run of the program called what, said with args, the first of its arguments, and
// what it wrote; nil when err is nil. A NotFound says it all itself.
func Failure(what string, args []string, err error) error {
	if exit := (*ExitError)(nil); errors.As(err, &exit) {
		return fmt.Errorf("%s: %s", strings.Join(append([]string{what}, args...), " "), exit.Message())
	}
	if missing := NotFound(""); err == nil || errors.As(err, &missing) {
		return err
	}
	return fmt.Errorf("%s: %w", what, err)
}

// output keeps the first max bytes written to it, all of them when max is 0, and drops the rest,
// so a child that writes too much is drained rather than blocked.
type output struct {
	b    bytes.Buffer
	max  int
	over bool
}

func (o *output) Write(p []byte) (int, error) {
	keep := p
	if room := o.max - o.b.Len(); o.max > 0 && len(p) > room {
		keep, o.over = p[:room], true
	}
	o.b.Write(keep)
	return len(p), nil
}

// status is a run's exit status as a shell gives it: 128 and the signal's number for one a signal
// ended.
func status(exit *exec.ExitError) int {
	if ws, ok := exit.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
		return 128 + int(ws.Signal())
	}
	return exit.ExitCode()
}

// ExitError is a run that exited non-zero, with its args, its status and what it wrote.
type ExitError struct {
	Args           []string
	Code           int // 128 and the signal's number when a signal ended it
	Stderr, Stdout []byte
}

func (e *ExitError) Error() string { return "exited non-zero: " + e.Message() }

// Message is what the run wrote to standard error, else to standard output, trimmed.
func (e *ExitError) Message() string {
	if msg := strings.TrimSpace(string(e.Stderr)); msg != "" {
		return msg
	}
	return strings.TrimSpace(string(e.Stdout))
}
