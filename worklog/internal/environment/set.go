package environment

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
)

// Runs is where runs work, each in its own environment and reviewed in its reviewer's
// (Environments.Reviewer), for a caller that has a run already: it collects and removes them, and
// can start none.
type Runs interface {
	// Collect is Environment.Collect, for the environment of the run in c; the Recommendations are
	// its reviewer's environment's.
	Collect(c Placed) Collected
	// Rest is Environment.Rest, for the environment of the run in c. An ErrNone when it has none.
	Rest(ctx context.Context, c Placed, read Reading) error
	// Remove is Environment.Remove, for the environment of the run in c and for its reviewer's: once
	// when they are the same.
	Remove(c Placed) (left []string)
	// Sweep is Sweeper.Sweep, for each environment of this machine that is one, once for those that share what it
	// looks through: it returns a line for each
	// thing deleted, and for each environment that failed.
	Sweep(ctx context.Context, runs func() ([]Checkout, error)) (said []string)
	// Missing is why the run in c has no environment to be collected from, an ErrNone, or nil when it
	// has one. It looks at nothing of the run.
	Missing(c Placed) error
}

// Environments are the configured environments. A run is prepared by one of them, and what an
// environment answers of itself, Allows and Preflight, asked of it, which For, Reviewer or Named gives.
type Environments interface {
	Runs
	// For is the environment of the run in c; an ErrNone when there is none. A c of a Repo alone is
	// any new run of that project's.
	For(c Placed) (Environment, error)
	// Reviewer is the environment the reviewers of the run in c work in, which may not be the run's;
	// an ErrNone when there is none.
	Reviewer(c Placed) (Environment, error)
	// Named is the environment called name, or for "" the one of a project that names none, which a
	// harness's sandbox key means; an ErrNone when there is none.
	Named(name string) (Environment, error)
}

// ErrNone is an environment that the configuration names and nothing here makes.
var ErrNone = errors.New("no such environment is built")

// Set is Environments over those made.
type Set struct {
	Default Environment            // Named("")
	ByName  map[string]Environment // the others
	// Name is the environment of a run of repo claimed in claimed, as Placed has it, "" for that of a
	// project that names none (config.Config.Place); nil is always that.
	Name func(repo, claimed string) string
	// Reviews is the name of the environment that reviews the runs of the one called name, "" being
	// Default for either; nil is each its own.
	Reviews func(name string) string
	// Away reports whether a run whose record keeps machine is on another machine than this one; nil is
	// that none is. Elsewhere is the environments of the runs on each such machine, by its name: a run
	// there works in one of those, and is reviewed here all the same.
	Away      func(machine string) bool
	Elsewhere map[string]There
}

// There is the environments of another machine.
type There struct {
	Host Environment // its bare host: of a run claimed in no environment
	// Playpen is the default playpen there, of a run claimed in one with no name (BySandbox), and ByName that
	// of each name configured. Nil is none.
	Playpen Environment
	ByName  map[string]Environment
}

// of is the environment of a run claimed in name; nil for none, as for a name the configuration no longer has:
// no other takes its place (ADR 0032).
func (t There) of(name string) Environment {
	switch name {
	case "", None:
		return t.Host
	case BySandbox:
		return t.Playpen
	}
	return t.ByName[name]
}

// NoMachineError is a run's machine that the configuration no longer has, by its name: an ErrNone, as none of
// that machine's environments is made.
type NoMachineError string

func (e NoMachineError) Error() string { return fmt.Sprintf("machine %q: %v", string(e), ErrNone) }

// Unwrap is ErrNone.
func (e NoMachineError) Unwrap() error { return ErrNone }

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

// names names the environment of the run in c and that of its reviewers. One claimed in no named
// environment is collected and removed as those of a project that names none are: by Default.
func (s Set) names(c Placed) (own, reviewer string) {
	if s.Name != nil {
		own = s.Name(c.Repo, c.Claimed)
	}
	if !Named(own) {
		own = ""
	}
	if s.Reviews == nil {
		return own, own
	}
	return own, s.Reviews(own)
}

// For implements Environments.
func (s Set) For(c Placed) (Environment, error) {
	if s.away(c) {
		claimed := c.Claimed
		if s.Name != nil {
			claimed = s.Name(c.Repo, claimed)
		}
		there, ok := s.Elsewhere[c.Machine]
		if !ok {
			return nil, NoMachineError(c.Machine)
		}
		if e := there.of(claimed); e != nil {
			return e, nil
		}
		return nil, fmt.Errorf("environment %q on machine %q: %w", claimed, c.Machine, ErrNone)
	}
	own, _ := s.names(c)
	return s.Named(own)
}

// away reports whether the run in c is on another machine than this one: its paths are then none here.
func (s Set) away(c Placed) bool { return s.Away != nil && s.Away(c.Machine) }

// Reviewer implements Environments.
func (s Set) Reviewer(c Placed) (Environment, error) {
	_, reviewer := s.names(c)
	return s.Named(reviewer)
}

// Missing implements Runs. A run on another machine is in one of its machine's.
func (s Set) Missing(c Placed) error {
	_, err := s.For(c)
	return err
}

// Collect implements Runs: with no environment, each method of what it returns says so.
func (s Set) Collect(c Placed) Collected {
	collect := func(e Environment, err error) Collected {
		if err != nil {
			return Uncollected(err)
		}
		return e.Collect(c.Checkout)
	}
	if own, reviewer := s.names(c); own == reviewer && !s.away(c) {
		return collect(s.Named(own))
	}
	return reviewedApart{Collected: collect(s.For(c)), reviewer: collect(s.Reviewer(c))}
}

// Rest implements Runs.
func (s Set) Rest(ctx context.Context, c Placed, read Reading) error {
	e, err := s.For(c)
	if err != nil {
		return err
	}
	return e.Rest(ctx, c.Checkout, read)
}

// Remove implements Runs.
func (s Set) Remove(c Placed) []string {
	remove := func(e Environment, err error) []string {
		if err != nil {
			return []string{fmt.Sprintf("not what its environment keeps of it: %v", err)}
		}
		return e.Remove(c.Checkout)
	}
	left := remove(s.For(c))
	if own, reviewer := s.names(c); own != reviewer || s.away(c) {
		left = append(left, remove(s.Reviewer(c))...)
	}
	return left
}

// Sweep implements Runs.
func (s Set) Sweep(ctx context.Context, runs func() ([]Checkout, error)) (said []string) {
	swept := map[string]bool{}
	for _, name := range slices.Sorted(maps.Keys(s.ByName)) {
		e, ok := s.ByName[name].(Sweeper)
		if !ok || swept[e.Sweeps()] {
			continue
		}
		swept[e.Sweeps()] = true
		deleted, err := e.Sweep(ctx, runs)
		said = append(said, deleted...)
		if err != nil {
			said = append(said, fmt.Sprintf("environment %q may keep what no record accounts for: %v; retried next refresh", name, err))
		}
	}
	return said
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

// Uncollected is a run whose work cannot be reached: each of its methods returns err.
func Uncollected(err error) Collected { return uncollected{err} }

// uncollected is a run whose work cannot be reached, for err.
type uncollected struct{ err error }

func (u uncollected) Store(context.Context) (Store, error)            { return Gone, u.err }
func (u uncollected) Awake(context.Context) (bool, error)             { return false, u.err }
func (u uncollected) Idle(context.Context) (bool, error)              { return false, u.err }
func (u uncollected) Rested(context.Context) (bool, error)            { return false, u.err }
func (u uncollected) Branches(context.Context) ([]string, error)      { return nil, u.err }
func (u uncollected) Fetch(context.Context, string, ...string) error  { return u.err }
func (u uncollected) File(context.Context, File, int) ([]byte, error) { return nil, u.err }
