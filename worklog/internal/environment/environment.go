// Package environment is where a run's agent works (ADR 0032): the [Environment] interface
// (Allows; Preflight of several harnesses at once; ReadyFor a project, else an [ErrNotReady], a
// [NotReadyError] naming both, which makes its runs wait; Prepare, whose Launch is the line a rex tab types; Collect, whose Collected
// hands over a run's commits, fetched into a repository of the caller's, and its files, as capped
// bytes, never a path; and Remove) and the types both sides name, including capability.go (the
// names of the capabilities, and [Lacks], the one answer to what a run does not get of its needs,
// from its machine and its environment together) and [ErrNoRuns], the refusal of a run in a vm.
// Package sandbox is its kind playpen, and package vm the guests of its kind vm; environmenttest
// is an in-memory fake for tests, holding a run's commits (a git bundle) and files too.
//
// set.go holds [Set], the configured environments as [Environments]: each run goes to the one it
// was claimed in (Placed.Claimed, the record's), else its project's, and its recommendations and
// removal to its reviewer's too (Runs, all that run and refresh take); For, Reviewer (a playpen
// always: the run's own, else the default one) and Named return one, or an error for a name with
// none. dispatch and tools take it, which main makes.
//
// It holds what both sides of the interface name and nothing of any kind: no policy, no profile,
// no directory of an environment's own.
package environment

import (
	"context"
	"errors"
	"fmt"

	"github.com/firefly-engineering/quartermaster/internal/vocab"
)

// Environment is one kind of place a run's agent works in, for the configuration it was made with.
type Environment interface {
	// Allows is what an agent inside can do, known before anything is made.
	Allows() Allows
	// Preflight is what a launch of each configured harness named would lack, one Readiness for each,
	// in their order: together, so that an environment looks once at what they share. It makes
	// nothing a run uses, and what it waits on is bounded.
	Preflight(ctx context.Context, harnesses ...string) []Readiness
	// ReadyFor is nil when a new agent of project repo can be prepared, as far as the project goes,
	// and an ErrNotReady when the developer must prepare the environment for it first. It is asked
	// before anything is closed, made or claimed for the agent, and makes nothing itself.
	ReadyFor(ctx context.Context, repo string) error
	// Prepare readies r's agent: the tools, the minted credentials, the read-only grants and the
	// files. What it returns is the launch line, and all a rex tab needs to run it. An error leaves
	// nothing to undo, and nothing for Launch.Started to be called on. It is an ErrNotReady when what
	// ReadyFor found is there no more.
	Prepare(ctx context.Context, r Run) (Launch, error)
	// Collect hands over the work of the run in c, whether or not it is there yet: nothing is read
	// before a method of what it returns is called.
	Collect(c Checkout) Collected
	// Remove deletes what the environment keeps of the finished run in c, which it need not know,
	// once the checkout itself is gone. It returns what it could not, one line each, each
	// completing "the checkout is removed but ".
	Remove(c Checkout) (left []string)
}

// Readiness is what a launch of a harness would lack, one line each.
type Readiness struct {
	// Failures is empty when it lacks nothing, or the environment can run no such harness.
	Failures []string
	// Warnings may get the launch refused, and hold nothing back.
	Warnings []string
}

// Checkout is a run's checkout. An environment may place what it keeps of the run by Repo and Name,
// so Prepare, Collect and Remove must be given the same ones: dispatch.CheckoutAt makes them all.
type Checkout struct {
	Repo string // the project, owner/repo
	Name string // the checkout's name, which with Repo tells the run from every other
	Path string // its directory on the host
}

// Placed is a run's checkout and where its record says it works: what Environments finds the run's
// environment by, which itself is given the Checkout alone. dispatch.PlacedOf makes it from the record.
type Placed struct {
	Checkout
	// Claimed is the environment the run was claimed in, as its record keeps it: a name, BySandbox or
	// None; "" for a record that does not say, or a run not claimed yet, whose project's it is.
	Claimed string
}

// What a run claimed in no named environment is recorded with. No environment can be named so.
const (
	BySandbox = vocab.DefaultPlaypen // in the default playpen, by its harness's sandbox key or its project's isolation
	None      = "+none"              // in none, with no boundary
)

// Named reports whether claimed, as Placed has it, is a configured environment's name, or was.
func Named(claimed string) bool { return claimed != "" && claimed != BySandbox && claimed != None }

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

// ErrNotReady is an environment that lacks what the runs of a project start from. The work waits until
// the developer makes it, with the command the error names; trying again before that changes nothing.
var ErrNotReady = errors.New(vocab.EnvironmentNotReady)

// NotReadyError is the ErrNotReady of an environment for a project, both as values for who reports the
// wait. Every ErrNotReady is one.
type NotReadyError struct {
	Environment string // its name
	Repo        string // the project, owner/repo
	Lacks       string // what is not there: "no template ready for …"
}

// Error names the command that makes what is not there.
func (e *NotReadyError) Error() string {
	return fmt.Sprintf("%v: environment %q has %s: run `worklog environment prepare %s %s`, which takes minutes",
		ErrNotReady, e.Environment, e.Lacks, e.Environment, e.Repo)
}

// Unwrap makes it an ErrNotReady.
func (e *NotReadyError) Unwrap() error { return ErrNotReady }

// Collected is a run's work as it leaves the environment, its commits and the files its stages
// leave, each by transfer: the caller is given no path to them, so an environment that shares no
// directory with the host can hand them over too. All of it is the agents', hostile input: nothing
// of theirs, a command or a repository's configuration, is run to hand it over.
type Collected interface {
	// Store says whose store the run's commits are in, and so whether there are any to fetch.
	Store(ctx context.Context) (Store, error)
	// Branches names the branches the run has, a jj bookmark being one.
	Branches(ctx context.Context) ([]string, error)
	// Fetch copies the commits of a run with a store of its own into the caller's repository, whose
	// git directory is gitDir, by refspecs, as `git fetch` takes them. It fetches no tags.
	Fetch(ctx context.Context, gitDir string, refspecs ...string) error
	// File is the content of file f, at most limit bytes. An fs.ErrNotExist is one not there yet, a
	// FileRefusal one refused for what it is, ErrNoReviewer recommendations nobody could have left
	// here, and any other error one that could not be read.
	File(ctx context.Context, f File, limit int) ([]byte, error)
}

// Store is whose store a run's commits are in.
type Store int

const (
	// Gone is a checkout that is not there.
	Gone Store = iota
	// Own is a store of the run's own, to fetch its commits from.
	Own
	// Shared is the project's store: the commits are there already, under the agent's own names, and
	// there is nothing to fetch.
	Shared
)

// File is a file a run's stage leaves.
type File int

const (
	// Report is the worker's, publish.ReportFile. A responder's answers are in it.
	Report File = iota
	// Recommendations is the reviewer's, publish.RecommendationsFile.
	Recommendations
)

// ErrNoReviewer is what reading Recommendations gives when the environment has nowhere for a
// reviewer. Whether one can be started is Preflight's to say, and Prepare's.
var ErrNoReviewer = errors.New("the environment has nowhere for a reviewer")

// FileRefusal is why a file a run left is refused, none of its content handed over.
type FileRefusal string

func (r FileRefusal) Error() string { return "the file is " + string(r) }

const (
	Symlink    FileRefusal = "a symlink, or in one"
	NotRegular FileRefusal = "not a regular file"
	TooLarge   FileRefusal = "over its size cap"
)

// Allows is what an environment lets an agent inside do. A field left at its zero value allows
// nothing. What a run there lacks is Lacks's to say, of it and its machine's capabilities.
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

// Host is what an agent with no boundary may do: all the developer may.
var Host = Allows{Nix: true, Network: NetworkOpen, SharedStore: true}
