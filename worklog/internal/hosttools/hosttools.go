// Package hosttools is the host's programs as ready clients: rex, jj, git and gh. worklog's main
// resolves their paths and environment once into a [Tools], taken by tools, dispatch, send,
// review, engine and sandbox, so a test stands in an in-process fake where main has an
// executable. [Tools.For] gives those a project's work runs with, under its GitHub identity.
//
// Like every package but main, this one reads neither the environment nor the cwd.
package hosttools

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/firefly-engineering/quartermaster/internal/command"
	"github.com/firefly-engineering/quartermaster/internal/identity"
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
	// Identity is the GitHub identity they run under, the zero one for the developer's default.
	Identity identity.Identity
	// ForProject gives the programs for the work of a project, owner/repo, under its identity; nil gives
	// every project these.
	ForProject func(repo string) Tools
	// login is Identity's Verify through its gh; nil for Tools that were not made by Under.
	login func(context.Context) error
	gh    string // the path of gh, for Minter
}

// Minter is the argv that mints the read-only GitHub token of a run under t's identity, account being the
// github_minter of its account (identity.Identity.Minter).
func (t Tools) Minter(account []string) []string { return t.Identity.Minter(account, t.gh) }

// LoggedIn says why gh has no login of t's identity to work under.
func (t Tools) LoggedIn(ctx context.Context) error {
	if t.login == nil {
		return t.Identity.LoggedIn()
	}
	return t.login(ctx)
}

// For is the programs for the work of project repo, owner/repo, under the identity its config names.
// Whatever reaches GitHub for a project, or makes a commit of it, runs through them. Their own For answers for
// the project it is given in turn, not for repo.
func (t Tools) For(repo string) Tools {
	if t.ForProject == nil {
		return t
	}
	out := t.ForProject(repo)
	out.ForProject = t.ForProject
	return out
}

// Programs are the paths of the host's programs, "" for one that was not found.
type Programs struct{ JJ, Git, GH string }

// Under are the programs at p with env, for the work of project repo under who. gh is refused while who
// has no login, as it would take the default identity's.
func (p Programs) Under(who identity.Identity, env []string, repo string) Tools {
	git := who.GitEnviron(env, p.GH, repo)
	t := Tools{gh: p.GH, Env: who.Environ(env), Identity: who, JJ: Program(p.JJ, git), Git: Program(p.Git, git), GH: Program(p.GH, who.Environ(env))}
	if who.Default() {
		return t
	}
	if gh := t.GH; gh != nil {
		t.login = func(ctx context.Context) error {
			return who.Verify(ctx, func(ctx context.Context, args ...string) ([]byte, error) { return gh(ctx, "", args...) })
		}
		login := t.login
		t.GH = func(ctx context.Context, dir string, args ...string) ([]byte, error) {
			if err := login(ctx); err != nil {
				return nil, err
			}
			return gh(ctx, dir, args...)
		}
	}
	if jj := t.JJ; jj != nil {
		t.JJ = func(ctx context.Context, dir string, args ...string) ([]byte, error) {
			out, err := jj(ctx, dir, append(who.JJArgs(), args...)...)
			if exit := (*command.ExitError)(nil); errors.As(err, &exit) {
				said := *exit
				said.Args = args // an error names the command by its first words
				err = &said
			}
			return out, err
		}
	}
	return t
}

// Program is the Exec of the executable at path, run directly with no shell and with env as its
// whole environment; nil when path is "", a program that was not found.
func Program(path string, env []string) Exec {
	if path == "" {
		return nil
	}
	return func(ctx context.Context, dir string, args ...string) ([]byte, error) {
		_, group := ctx.Value(inGroup{}).(bool)
		c := command.Call{Path: path, Dir: dir, Env: env, Args: args, Group: group}
		if _, ok := ctx.Value(unasking{}).(bool); ok {
			c.Env = append(slices.Clone(env), neverAsk...) // the last of a name wins
			c.Group, c.Detached, c.WaitDelay = true, true, unaskingDelay
		}
		return c.Run(ctx)
	}
}

type inGroup struct{}

// InGroup is ctx for the runs of a Program that are to end whole with it: each is a command.Call's
// Group. The others share this process's group, as one that asks for a passphrase on the terminal must.
func InGroup(ctx context.Context) context.Context { return context.WithValue(ctx, inGroup{}, true) }

type unasking struct{}

// Unasking is ctx for the runs of a Program that ask nobody anything, as no one may be there to answer: git,
// and the ssh it starts, have no terminal and no program to ask for a password with, so what needs one
// fails. Each ends whole with ctx, as InGroup's.
func Unasking(ctx context.Context) context.Context {
	return context.WithValue(ctx, unasking{}, true)
}

// neverAsk has git ask for nothing on a terminal, nor by any askpass program, the empty one standing for
// none, and ssh the same.
var neverAsk = []string{"GIT_TERMINAL_PROMPT=0", "GIT_ASKPASS=", "SSH_ASKPASS_REQUIRE=never"}

// unaskingDelay is how long such a run waits for what it left behind, as a shared ssh connection, to let
// go of its output.
const unaskingDelay = 2 * time.Second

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
