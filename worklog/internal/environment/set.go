package environment

import (
	"context"
	"errors"
	"fmt"
)

// Runs is where runs work, each in its own project's environment: all a caller needs that has a run
// already.
type Runs interface {
	// Prepare is Environment.Prepare, in the environment of r's project.
	Prepare(ctx context.Context, r Run) (Launch, error)
	// Collect is Environment.Collect, for the environment of c's project.
	Collect(c Checkout) Collected
	// Remove is Environment.Remove, for the environment of c's project.
	Remove(c Checkout) (left []string)
}

// Environments are the configured environments. What an environment answers of itself, Allows and
// Preflight, is asked of one of them, which For or Named gives.
type Environments interface {
	Runs
	// For is the environment of repo's runs; an ErrNone when there is none.
	For(repo string) (Environment, error)
	// Named is the environment called name, or for "" the one of a project that names none, which a
	// harness's sandbox key means; an ErrNone when there is none.
	Named(name string) (Environment, error)
}

// ErrNone is an environment that the configuration names and nothing here makes.
var ErrNone = errors.New("no such environment is built")

// Set is Environments over those made.
type Set struct {
	Default Environment              // Named("")
	ByName  map[string]Environment   // the others
	Name    func(repo string) string // the environment repo's project names, "" for none; nil is none
}

var _ Environments = Set{}

// Named implements Environments. A name with no entry gets no other environment in its place.
func (s Set) Named(name string) (Environment, error) {
	e := s.Default
	if name != "" {
		e = s.ByName[name]
	}
	if e == nil {
		return nil, fmt.Errorf("environment %q: %w", name, ErrNone)
	}
	return e, nil
}

// For implements Environments.
func (s Set) For(repo string) (Environment, error) {
	if s.Name == nil {
		return s.Named("")
	}
	return s.Named(s.Name(repo))
}

// Prepare implements Runs.
func (s Set) Prepare(ctx context.Context, r Run) (Launch, error) {
	e, err := s.For(r.Repo)
	if err != nil {
		return Launch{}, err
	}
	return e.Prepare(ctx, r)
}

// Collect implements Runs: with no environment, each method of what it returns says so.
func (s Set) Collect(c Checkout) Collected {
	e, err := s.For(c.Repo)
	if err != nil {
		return uncollected{err}
	}
	return e.Collect(c)
}

// Remove implements Runs.
func (s Set) Remove(c Checkout) []string {
	e, err := s.For(c.Repo)
	if err != nil {
		return []string{fmt.Sprintf("not what its environment keeps of it: %v", err)}
	}
	return e.Remove(c)
}

// uncollected is a run whose work cannot be reached, for err.
type uncollected struct{ err error }

func (u uncollected) Store(context.Context) (Store, error)            { return Gone, u.err }
func (u uncollected) Branches(context.Context) ([]string, error)      { return nil, u.err }
func (u uncollected) Fetch(context.Context, string, ...string) error  { return u.err }
func (u uncollected) File(context.Context, File, int) ([]byte, error) { return nil, u.err }
