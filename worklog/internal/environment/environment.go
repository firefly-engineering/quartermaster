// Package environment is where a run's agent works (ADR 0032): the one interface the worklog
// prepares, launches, collects from, preflights and removes a run through. Package sandbox is its
// one kind, playpen; environmenttest is a fake for the tests of the packages that take one.
//
// It holds what both sides of the interface name and nothing of any kind: no policy, no profile,
// no directory of an environment's own.
package environment

import (
	"context"
	"errors"
)

// Environment is one kind of place a run's agent works in, for the configuration it was made with.
type Environment interface {
	// Allows is what an agent inside can do, known before anything is made.
	Allows() Allows
	// Preflight is what a launch of the configured harness called harness would lack, one line
	// each, none when it lacks nothing or the harness runs in no environment; warnings may get the
	// launch refused, and hold nothing back. It only reads files.
	Preflight(harness string) (failures, warnings []string)
	// Prepare readies r's agent: the tools, the minted credentials, the read-only grants and the
	// files. What it returns is the launch line, and all a rex tab needs to run it. An error leaves
	// nothing to undo, and nothing for Launch.Started to be called on.
	Prepare(ctx context.Context, r Run) (Launch, error)
	// Collect says where the work of the run in c is, whether or not it is there yet. It touches
	// nothing.
	Collect(c Checkout) Collected
	// Remove deletes what the environment keeps of the finished run in c, which it need not know,
	// once the checkout itself is gone. It returns what it could not, one line each, each
	// completing "the checkout is removed but ".
	Remove(c Checkout) (left []string)
}

// Checkout is a run's checkout. An environment may place what it keeps of the run by Repo and Name,
// so Prepare, Collect and Remove must be given the same ones: dispatch.CheckoutAt makes them all.
type Checkout struct {
	Repo string // the project, owner/repo
	Name string // the checkout's name, which with Repo tells the run from every other
	Path string // its directory on the host
}

// Run is one agent to prepare.
type Run struct {
	Checkout          // the run's, made already
	Harness  string   // the harness's name in the configuration
	Args     []string // the arguments the harness's program starts with
	// Review is true for a reviewer: it may only read the checkout and has no GitHub credential,
	// and it starts in a directory of its own, made anew for it, holding Files alone.
	Review bool
	// Shared is true when the checkout shares its project's store (Allows.SharedStore).
	Shared bool
	// ReadOnly are directories the agent may read beside the checkout, and not write.
	ReadOnly []string
	// Files are what the agent is given, by slash-separated path in the directory it starts in. An
	// implementer's are each directly under publish.ReportDir, and one with nil content is removed.
	Files map[string][]byte
}

// Launch is a prepared agent, ready to start.
type Launch struct {
	// Argv is the command line the agent's tab types. Arguments added at its end are the harness's.
	Argv []string
	// Dir is the directory the tab starts in.
	Dir string
	// Refused is the environment's refusal of the launch on the tab's screen, an ErrRefused, or nil
	// when the screen shows none. Nil when the environment never refuses that way.
	Refused func(screen []byte) error
	// Started is to be called once the agent has reported its first status, or its launch is given
	// up: until then the environment may hold back another launch. Calling it
	// again does nothing. Nil when it holds none.
	Started func()
}

// ErrRefused is what a launch the environment itself refused is, whatever its text: starting it
// again would be refused again.
var ErrRefused = errors.New("the environment refused the run")

// Collected is where a run's work is, as paths on the host.
type Collected struct {
	// Commits is a repository to fetch the run's commits from. It is the agent's: run nothing in it.
	Commits string
	// Report is the worker's report file.
	Report string
	// Recommendations is the reviewer's file; "" when the environment has nowhere for a reviewer.
	Recommendations string
}

// Allows is what an environment lets an agent inside do. A field left at its zero value allows
// nothing.
type Allows struct {
	Nix     bool    // nix builds and evaluates inside
	Network Network // what the agent can reach
	// SharedStore is true when a checkout may share its project's store.
	SharedStore bool
	// NoSharedStore is why SharedStore is false, for the developer; "" when there is no more to say.
	NoSharedStore string
}

// Network is what an agent can reach from its environment.
type Network string

// NetworkOpen is every host: credentials may be confined, traffic is not.
const NetworkOpen Network = "open"
