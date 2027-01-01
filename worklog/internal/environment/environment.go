// Package environment is where a run's agent works (ADR 0032): the [Environment] interface
// (Allows; Preflight of several harnesses at once; ReadyFor a project, else a [NotReadyError]
// naming both, which makes its runs wait; Prepare, whose Launch is the line a rex tab types;
// Collect, whose Collected hands over a run's commits, fetched into a repository of the caller's,
// and its files, as capped bytes, never a path; and Remove) and the types both sides name,
// including capability.go (the names of the capabilities, and [Lacks], the one answer to what a run
// does not get of its needs, from its machine and its environment together) and version.go (harness
// version commands, SemVer parsing and comparison, and version probing on a machine).
// Package sandbox is its kinds playpen, container and host, and package vm the guests of its kind vm; environmenttest
// is an in-memory fake for tests, holding a run's commits (a git bundle) and files too. [TokenRenewer]
// is one whose live runs hold tokens that this machine renews, and [Preparer] one that is prepared for a
// project by its machine, [Grounded] one that rests on more of its machine than programs, [VersionChecker]
// one that carries its own harnesses and compares their versions with this machine's for preflight, and
// [Sweeper] one that may keep something of a run no record accounts for.
//
// set.go holds [Set], the configured environments as [Environments]: each run goes to the one it
// was claimed in (Placed.Claimed, the record's), else its project's, and its recommendations and
// removal to its reviewer's too (Runs, all that run and refresh take); For, Reviewer (a playpen
// always: the run's own, else the default one) and Named return one, or an error for a name with
// none. A run on another machine has its environment among that machine's ([There]), by its claim alone.
// dispatch and tools take it, which main makes.
//
// It holds what both sides of the interface name and nothing of any kind: no policy, no profile,
// no directory of an environment's own.
package environment

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/firefly-engineering/quartermaster/internal/vocab"
)

// Environment is one kind of place a run's agent works in, for the configuration it was made with.
type Environment interface {
	// Allows is what an agent inside can do, known before anything is made.
	Allows() Allows
	// Preflight is what a launch of each configured harness named would lack, one Readiness for each,
	// in their order: together, so that an environment looks once at what they share. It makes
	// nothing for a run, though it may keep an answer that a launch reads again, and what it waits on is bounded.
	Preflight(ctx context.Context, harnesses ...string) []Readiness
	// ReadyFor is nil when an agent on harness can be prepared in checkout c, as far as c's project
	// goes, and a *NotReadyError when the developer must prepare the environment for it first. It is asked
	// before anything is closed, made or claimed for the agent, and makes nothing itself.
	ReadyFor(ctx context.Context, c Checkout, harness string) error
	// Prepare readies r's agent: the tools, the minted credentials, the read-only grants and the
	// files. What it returns is the launch line, and all a rex tab needs to run it. An error leaves
	// nothing to undo, and nothing for Launch.Started to be called on. It is a *NotReadyError when what
	// ReadyFor found is there no more.
	Prepare(ctx context.Context, r Run) (Launch, error)
	// Collect hands over the work of the run in c, whether or not it is there yet: nothing is read
	// before a method of what it returns is called.
	Collect(c Checkout) Collected
	// Rest gives back what the environment holds of the host for the run in c, as a guest's memory, while
	// nobody works in it, and nothing of its work: the next Prepare or Collect takes it again. It does
	// nothing when there is nothing to give back, or when it finds an agent there, or one between its
	// Prepare and its Launch.Started, or when a Collect is reading there: it waits for neither. With AllRead,
	// what it stops is as Collected.Rested tells, until something starts it again. It takes the caller's word
	// for that: Collected.Idle is how the caller knows.
	Rest(ctx context.Context, c Checkout, read Reading) error
	// Remove deletes what the environment keeps of the finished run in c, which it need not know,
	// once the checkout itself is gone, or of a run that moved to another environment with its work. It
	// returns what it could not, one line each, each completing "the checkout is removed but ". An
	// environment on another machine deletes the checkout too, which nothing here can, and what it returns
	// is then why the run is not removed.
	Remove(c Checkout) (left []string)
}

// TokenRenewer is an Environment some of whose runs hold tokens that expire before they end, and that this
// machine alone can renew: one that isolates runs on another machine must be one (ADR 0033).
type TokenRenewer interface {
	// RenewTokens renews what is near its end of those of the run in c, whose agent on harness is at work, and
	// reports whether any was. One it could not renew is as it was, and is tried again by the next call.
	RenewTokens(ctx context.Context, c Checkout, harness string) (renewed bool, err error)
}

// Sweeper is an Environment that may keep something of a run that no record accounts for: one whose dispatch was
// killed before it claimed the run, or one that a Remove could not delete.
type Sweeper interface {
	// Sweep deletes what is kept of every run whose checkout is not among those runs returns and that was never
	// claimed (Launch.Started), or was to be removed, and says each thing it deleted. It leaves what any other
	// run left, as nobody may have collected its work, and a run between its Prepare and its Launch.Started, for which it does not wait, and
	// calls runs again once it holds a run against a new Prepare: what runs returns must be read anew by each
	// call. When runs fails, nothing it might have named is deleted.
	Sweep(ctx context.Context, runs func() ([]Checkout, error)) (deleted []string, err error)
	// Sweeps names what Sweep looks through. Environments that give the same sweep the same, so one of them is asked.
	Sweeps() string
}

// Preparer is an Environment that is prepared for a project by its machine, not by its name.
type Preparer interface {
	// Prepared names what the runs of project repo start from there, another for each flake.lock of its trunk, and
	// reports whether it is there. It is "", and ready, for a project that needs nothing prepared. It makes nothing.
	Prepared(ctx context.Context, repo string) (name string, ready bool, err error)
	// PrepareFor makes what ReadyFor finds missing for project repo, for as long as that takes, and says each
	// thing it does, or found done. Once ctx ends it stops, and leaves nothing half made.
	PrepareFor(ctx context.Context, repo string, say func(line string)) error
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
	// Machine is the configured machine the run is on, as its record keeps it; "" is this one.
	Machine string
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
	// Past is what becomes of the work the environment holds of an earlier agent of the checkout. Only
	// an environment that keeps the checkout itself (Allows.OffHost) reads it.
	Past Past
}

// Past is what an agent starts from when the environment keeps the checkout itself.
type Past int

const (
	// PastKept goes on with what is there, and starts anew when nothing is.
	PastKept Past = iota
	// PastNone starts anew: what is there was given to nobody, and is removed.
	PastNone
	// PastNeeded goes on with what is there, and is refused when nothing is.
	PastNeeded
)

// Launch is a prepared agent, ready to start.
type Launch struct {
	// Argv is the command line the agent's tab types. Arguments added at its end are the harness's, and
	// may only be words that a shell reads as they are.
	Argv []string
	// Dir is the directory the tab starts in.
	Dir string
	// Refused is the environment's refusal of the launch on the tab's screen, an ErrRefused, or nil
	// when the screen shows none. Nil when the environment never refuses that way.
	Refused func(screen []byte) error
	// UnseenHint is why rex may see no agent where one started (a rex.NotStartedError), for the developer:
	// it ends that error. "" when the environment has no cause of its own to name.
	UnseenHint string
	// Whole is true when Argv takes no more arguments, the harness's being in what it runs, and starts
	// one agent: another try needs a launch of its own.
	Whole bool
	// Fresh is true when an environment that keeps its checkout itself (Allows.OffHost) made a new
	// checkout rather than going on with an earlier agent's work.
	Fresh bool
	// HarnessVersion is the version of the harness the agent will run on inside an environment that
	// carries its own (a vm guest or a container); "" when unknown or when the harness runs on the machine.
	HarnessVersion string
	// Started is to be called once the agent has reported its first status and its run is claimed, or its
	// launch is given up: until then the environment may hold back another launch, and Rest and Sweep leave
	// the run alone. A rework's is called before its record names its checkout. Calling it
	// again does nothing. Nil when it holds none. Each of the warnings is one line for the developer, of a run
	// that goes on but is not as safe as it should be.
	Started func() (warnings []string)
	// Renew readies another start of Argv, once the agent of one start did not come up. Nil when there
	// is nothing to ready.
	Renew func(ctx context.Context) error
	// Undo removes what Prepare made for an agent that is given up on before it was given any work, its
	// credentials above all, and nothing that an earlier agent left. Nil when it made nothing.
	Undo func(ctx context.Context) error
	// SetAside renames the report an earlier agent left (publish.ReportFile), so that none is collected,
	// and returns what puts it back. Nil when the checkout is on the host, for the caller to do it there.
	SetAside func(ctx context.Context) (restore func(ctx context.Context) error, err error)
	// ReadOnly is where the agent finds each of Run.ReadOnly; nil is where they were given.
	ReadOnly []string
	// Warnings are for the developer: the agent starts all the same.
	Warnings []string
}

// ErrRefused is what a launch the environment itself refused is, whatever its text: starting it
// again would be refused again.
var ErrRefused = errors.New("the environment refused the run")

// NotReadyError is an environment that lacks what the runs of a project start from. The work waits
// until the developer makes it, with the command the error names; trying again before that changes
// nothing. It is the one error that says so, and there is no sentinel beside it: whoever finds the
// wait has the environment, or the machine, and the project to report it with.
type NotReadyError struct {
	Environment string // its name; "" with a Machine, whose playpens and containers are all prepared as one
	Machine     string // the configured machine it is on, when that is another than this one
	Repo        string // the project, owner/repo
	Lacks       string // what is not there: "no template ready for …"
	First       string // what the developer must do before the command makes it, "" for nothing
}

// Error names the command that makes what is not there.
func (e *NotReadyError) Error() string {
	u := vocab.Unprepared{Environment: e.Environment, Machine: e.Machine, Repo: e.Repo}
	kind, name := u.Subject()
	return fmt.Sprintf("%s: %s %q has %s: %s, which takes minutes", vocab.EnvironmentNotReady, kind, name, e.Lacks, u.Run(e.First))
}

// Reading is what the caller of Rest knows of the run's report.
type Reading bool

const (
	// Unread is a report that may have to be read yet.
	Unread Reading = false
	// AllRead is one read after Collected.Idle said true, with nothing of it left to take in: no later look
	// needs to start the environment again for it.
	AllRead Reading = true
)

// Collected is a run's work as it leaves the environment, its commits and the files its stages
// leave, each by transfer: the caller is given no path to them, so an environment that shares no
// directory with the host can hand them over too. All of it is the agents', hostile input: nothing
// of theirs, a command or a repository's configuration, is run to hand it over.
type Collected interface {
	// Store says whose store the run's commits are in, and so whether there are any to fetch.
	Store(ctx context.Context) (Store, error)
	// Awake reports whether the work can be read as things are: when it is false, Branches, Fetch and File
	// first start what the environment keeps it in.
	Awake(ctx context.Context) (bool, error)
	// Idle reports whether no agent is there, nor one between its Prepare and its Launch.Started: what File
	// reads after a true is then the last there is, until another Prepare. An agent may outlive its tab. It
	// starts nothing. An environment whose Rest does nothing need not look, and says false.
	Idle(ctx context.Context) (bool, error)
	// Rested reports whether the work is as the last report read left it: Rest stopped what holds it, told
	// AllRead, and nothing was started there since. It starts nothing.
	Rested(ctx context.Context) (bool, error)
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
	// OffHost is true when the environment keeps the run's checkout itself. The one on the host is then
	// what the agent's was made from: no agent ever writes there, and its work is had by Collect alone.
	OffHost bool
}

// The credentials a claude agent inside a boundary is given: the host each is for, the variable of the
// harness's environment it is in, and the start of the paths it is for, on either host.
const (
	ModelHost      = "api.anthropic.com"
	ModelToken     = "CLAUDE_CODE_OAUTH_TOKEN"
	GitHubHost     = "api.github.com"
	GitHubToken    = "GH_TOKEN"
	CredentialPath = "/"
)

// Network is what an agent can reach from its environment.
type Network string

// NetworkOpen is every host: credentials may be confined, traffic is not.
const NetworkOpen Network = "open"

// Host is what an agent with no boundary may do: all the developer may.
var Host = Allows{Nix: true, Network: NetworkOpen, SharedStore: true}

// Grounded is an environment that rests on more of its machine than programs on its PATH, whichever harness runs there.
type Grounded interface {
	// Ground is what the machine lacks of that, one line each. It changes nothing.
	Ground(ctx context.Context) ([]string, error)
}

// VersionChecker is an Environment that carries its own harnesses (such as a container image) and can
// compare their versions with this machine's for preflight, without running on every dispatch.
type VersionChecker interface {
	// CheckVersions compares each named harness's version in the environment with this machine's,
	// returning any warnings for each harness in the same order as harnesses. It changes nothing.
	CheckVersions(ctx context.Context, harnesses ...string) [][]string
}

// Preparers are several to prepare as one.
type Preparers []Preparer

// Prepared implements Preparer: it names all, ready once each is.
func (all Preparers) Prepared(ctx context.Context, repo string) (name string, ready bool, err error) {
	names := make([]string, len(all))
	ready = true
	for i, p := range all {
		one, ok, err := p.Prepared(ctx, repo)
		if err != nil {
			return "", false, err
		}
		names[i], ready = one, ready && ok
	}
	return strings.Join(names, "+"), ready, nil
}

// PrepareFor implements Preparer. One that is ready is left alone, as it may have nothing to prepare at all, and one that
// fails stops no other.
func (all Preparers) PrepareFor(ctx context.Context, repo string, say func(string)) error {
	var errs []error
	for _, p := range all {
		if _, ready, err := p.Prepared(ctx, repo); len(all) > 1 && err == nil && ready {
			continue
		}
		errs = append(errs, p.PrepareFor(ctx, repo, say))
	}
	return errors.Join(errs...)
}
