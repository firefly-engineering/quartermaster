// Package hosttools is the host's programs as ready clients: rex, jj, git and gh. main resolves
// their paths and environment once into a Tools, which every package takes, so a test stands in
// an in-process fake where main has an executable.
//
// Like every package but main, this one reads neither the environment nor the cwd.
package hosttools

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/firefly-engineering/quartermaster/internal/command"
	"github.com/firefly-engineering/quartermaster/internal/rex"
)

// Exec runs one program with args in dir, "" for this process's, and returns its standard
// output. A run that exits non-zero returns a *command.ExitError. Tests stand in a fake for it.
type Exec func(ctx context.Context, dir string, args ...string) ([]byte, error)

// Tools are the host's programs. The zero value has none of them.
type Tools struct {
	Rex rex.Client // the zero Client when rex was not found
	// JJ, Git and GH are nil when the program was not found.
	JJ, Git, GH Exec
	// Env is the environment they run with, whose PATH a sandboxed launch's programs are looked
	// up on.
	Env []string
}

// Program is the Exec of the executable at path, run directly with no shell and with env as its
// whole environment; nil when path is "", a program that was not found.
func Program(path string, env []string) Exec {
	if path == "" {
		return nil
	}
	return func(ctx context.Context, dir string, args ...string) ([]byte, error) {
		return command.Run(ctx, path, dir, env, args)
	}
}

// Run runs bin, named what in errors, with args in dir, and returns its standard output. A nil bin
// is a program not found on PATH.
func Run(ctx context.Context, what string, bin Exec, dir string, args ...string) (string, error) {
	if bin == nil {
		return "", fmt.Errorf("%s not found on PATH", what)
	}
	out, err := bin(ctx, dir, args...)
	if exit := (*command.ExitError)(nil); errors.As(err, &exit) {
		return "", fmt.Errorf("%s %s: %s", what, strings.Join(args[:min(len(args), 3)], " "), exit.Message())
	}
	if err != nil {
		return "", fmt.Errorf("%s: %w", what, err)
	}
	return string(out), nil
}
