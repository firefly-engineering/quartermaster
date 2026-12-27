package environment

import (
	"context"
	"errors"
	"fmt"
)

// Runs is where runs work, each in its own project's environment and reviewed in its reviewer's
// (Environments.Reviewer), for a caller that has a run already: it collects and removes them, and
// can start none.
type Runs interface {
	// Collect is Environment.Collect, for the environment of c's project; the Recommendations are
	// its reviewer's environment's.
	Collect(c Checkout) Collected
	// Remove is Environment.Remove, for the environment of c's project and for its reviewer's: once
	// when they are the same.
	Remove(c Checkout) (left []string)
}

// Environments are the configured environments. A run is prepared by one of them, and what an
// environment answers of itself, Allows and Preflight, asked of it, which For, Reviewer or Named gives.
type Environments interface {
	Runs
	// For is the environment of repo's runs; an ErrNone when there is none.
	For(repo string) (Environment, error)
	// Reviewer is the environment the reviewers of repo's runs work in, which may not be the runs';
	// an ErrNone when there is none.
	Reviewer(repo string) (Environment, error)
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
	// Reviews is the name of the environment that reviews the runs of the one called name, "" being
	// Default for either; nil is each its own.
	Reviews func(name string) string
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

// names names the environment of repo's runs and that of their reviewers.
func (s Set) names(repo string) (own, reviewer string) {
	if s.Name != nil {
		own = s.Name(repo)
	}
	if s.Reviews == nil {
		return own, own
	}
	return own, s.Reviews(own)
}

// For implements Environments.
func (s Set) For(repo string) (Environment, error) {
	own, _ := s.names(repo)
	return s.Named(own)
}

// Reviewer implements Environments.
func (s Set) Reviewer(repo string) (Environment, error) {
	_, reviewer := s.names(repo)
	return s.Named(reviewer)
}

// Collect implements Runs: with no environment, each method of what it returns says so.
func (s Set) Collect(c Checkout) Collected {
	own, reviewer := s.names(c.Repo)
	if own == reviewer {
		return s.collect(own, c)
	}
	return reviewedApart{Collected: s.collect(own, c), reviewer: s.collect(reviewer, c)}
}

func (s Set) collect(name string, c Checkout) Collected {
	e, err := s.Named(name)
	if err != nil {
		return uncollected{err}
	}
	return e.Collect(c)
}

// Remove implements Runs.
func (s Set) Remove(c Checkout) []string {
	own, reviewer := s.names(c.Repo)
	left := s.remove(own, c)
	if reviewer != own {
		left = append(left, s.remove(reviewer, c)...)
	}
	return left
}

func (s Set) remove(name string, c Checkout) []string {
	e, err := s.Named(name)
	if err != nil {
		return []string{fmt.Sprintf("not what its environment keeps of it: %v", err)}
	}
	return e.Remove(c)
}

// reviewedApart is the work of a run whose reviewer works in another environment than its own.
type reviewedApart struct {
	Collected
	reviewer Collected
}

// File implements Collected.
func (r reviewedApart) File(ctx context.Context, f File, limit int) ([]byte, error) {
	if f == Recommendations {
		return r.reviewer.File(ctx, f, limit)
	}
	return r.Collected.File(ctx, f, limit)
}

// uncollected is a run whose work cannot be reached, for err.
type uncollected struct{ err error }

func (u uncollected) Store(context.Context) (Store, error)            { return Gone, u.err }
func (u uncollected) Branches(context.Context) ([]string, error)      { return nil, u.err }
func (u uncollected) Fetch(context.Context, string, ...string) error  { return u.err }
func (u uncollected) File(context.Context, File, int) ([]byte, error) { return nil, u.err }
