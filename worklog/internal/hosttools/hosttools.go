// Package hosttools is the host's programs as ready clients: rex, jj, git and gh. worklog's main
// resolves their paths and environment once into a [Tools], taken by tools, dispatch, send,
// review, engine and sandbox, so a test stands in an in-process fake where main has an
// executable.
//
// Like every package but main, this one reads neither the environment nor the cwd.
package hosttools

import (
	"context"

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
		_, group := ctx.Value(inGroup{}).(bool)
		return command.Call{Path: path, Dir: dir, Env: env, Args: args, Group: group}.Run(ctx)
	}
}

type inGroup struct{}

// InGroup is ctx for the runs of a Program that are to end whole with it: each is a command.Call's
// Group. The others share this process's group, as one that asks for a passphrase on the terminal must.
func InGroup(ctx context.Context) context.Context { return context.WithValue(ctx, inGroup{}, true) }

// Run runs bin, named what in errors, with args in dir, and returns its standard output. A nil bin
// is a program not found on PATH.
func Run(ctx context.Context, what string, bin Exec, dir string, args ...string) (string, error) {
	if bin == nil {
		return "", command.NotFound(what)
	}
	out, err := bin(ctx, dir, args...)
	if err != nil {
		return "", command.Failure(what, args[:min(len(args), 3)], err)
	}
	return string(out), nil
}
