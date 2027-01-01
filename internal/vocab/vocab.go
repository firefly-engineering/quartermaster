// Package vocab is what the worklog and bosun both know about a record: [Record], its shape as
// the worklog's verbs print it and bosun decodes it, with [Record.Claimed] and [Record.Reopenable]
// (who may reopen which finished record, spec §4.3) on it; and names and pure functions: states,
// kinds, a run's phases and their table (ADR 0028), its stages (ADR 0029), the `left_triage` and
// `acked` keys, a ref's record id and branch, a checkout's branch (a rework's suffix aside), the
// PR number of a `pr`, the texts of an environment at its cap, of one not prepared for the
// project, and of a pool with no machine free, the needs an issue's labels add, the `WAITING`
// summary prefixes, the `answer:` to a triage, a refused dispatch's text, the choices beside
// a profile and which projects one has, and what `worklog environment tend` is given and answers (images.go). Names, plain types
// and pure functions only: it imports nothing of worklog/ or bosun/, which cannot import each
// other's internals (ADR 0015).
package vocab

import (
	"slices"
	"strconv"
	"strings"

	"github.com/firefly-engineering/quartermaster/internal/tracker"
)

// The states of a record, as its `state` key and the record view name them (spec §4.2).
const (
	Todo       = "TODO"
	InProgress = "IN_PROGRESS"
	InReview   = "IN_REVIEW"
	Waiting    = "WAITING"
	Done       = "DONE"
	Dropped    = "DROPPED"
)

// Terminal reports whether a record in state is finished: DONE or DROPPED.
func Terminal(state string) bool { return state == Done || state == Dropped }

// Kind is what a record is, its `kind` key (ADR 0021).
type Kind string

// The kinds a record has.
const (
	KindIssue    Kind = "issue"    // a tracker issue's work: it has a ref
	KindBatch    Kind = "batch"    // several issues run by one agent: no ref, its members name it in `batch`
	KindDecision Kind = "decision" // an entry of *Decisions for you*
	KindTriage   Kind = "triage"   // an issue awaiting triage
	KindAction   Kind = "action"   // a manual action, with a checkbox
	KindRitual   Kind = "ritual"   // a due ritual
	KindEvent    Kind = "event"    // something of a bosun tick that only the developer can settle (ADR 0018)
	KindSend     Kind = "send"     // work sent to another repo
)

// Kinds lists every kind, in the order above.
func Kinds() []Kind {
	return []Kind{KindIssue, KindBatch, KindDecision, KindTriage, KindAction, KindRitual, KindEvent, KindSend}
}

// Valid reports whether k is one of Kinds.
func (k Kind) Valid() bool { return slices.Contains(Kinds(), k) }

// Refused is what a refused dispatch says: its record is IN_PROGRESS, DONE or DROPPED. bosun
// finds it in the CLI's error text, to tell a dispatch of a record that someone else claimed
// from a failure (ADR 0021).
const Refused = "it is claimed or finished already"

// EnvironmentFull is what a fresh dispatch into an environment at its cap says (ADR 0032). bosun
// finds it in the CLI's error text, to tell work that waits for a place from a failure.
const EnvironmentFull = "its environment has no room for another run"

// EnvironmentAtCap is the refusal that says EnvironmentFull of the environment called name, up to the count of its runs.
func EnvironmentAtCap(name string) string {
	return atCap + strconv.Quote(name) + " is at its cap"
}

const atCap = EnvironmentFull + ": environment "

// FullEnvironmentIn is the name of the environment that text, a refusal that holds an EnvironmentAtCap, says is
// full; ok is false when it names none.
func FullEnvironmentIn(text string) (name string, ok bool) {
	_, rest, _ := strings.Cut(text, atCap)
	quoted, err := strconv.QuotedPrefix(rest)
	if err != nil {
		return "", false
	}
	name, err = strconv.Unquote(quoted)
	return name, err == nil
}

// EnvironmentNotReady is what a dispatch says whose environment must be prepared for the project
// first, by bosun or by the developer (ADR 0032, ADR 0036). bosun finds it as it finds EnvironmentFull.
const EnvironmentNotReady = "its environment is not prepared for the project"

// RefusalWarning starts the last line of a fresh dispatch's refusal when trunk could not be fetched before it,
// so that the refusal may rest on an old one: what follows says why. bosun finds it as it finds EnvironmentFull.
const RefusalWarning = "\nwarning: "

// Unprepared is what must be prepared for project Repo before its work goes on: the environment
// called Environment, or the playpens and containers of the configured Machine, another than the main one. With no Repo it
// is the environment's base.
type Unprepared struct {
	Environment string `json:"environment,omitempty"`
	Machine     string `json:"machine,omitempty"`
	Repo        string `json:"repo,omitempty"`
}

// prepareCommand starts every Unprepared's Command.
const prepareCommand = "worklog environment prepare "

// Subject is what u is, before its name.
func (u Unprepared) Subject() (kind, name string) {
	if u.Machine != "" {
		return "machine", u.Machine
	}
	return "environment", u.Environment
}

// What is u for a reader.
func (u Unprepared) What() string {
	kind, name := u.Subject()
	if u.Repo == "" {
		return "the base of " + kind + " " + name
	}
	return kind + " " + name + " for " + u.Repo
}

// Command is what the developer runs to prepare u by hand.
func (u Unprepared) Command() string {
	if u.Machine != "" {
		return prepareCommand + "--machine " + u.Machine + " " + u.Repo
	}
	return strings.TrimSuffix(prepareCommand+u.Environment+" "+u.Repo, " ")
}

// Run tells the developer to prepare u by hand, once they did first, "" for nothing.
func (u Unprepared) Run(first string) string {
	if first != "" {
		first += ", then "
	}
	return first + "run `" + u.Command() + "`"
}

// AsksFirst reports whether text holds a Run with something to do first: what is there is prepared, and will not do.
func AsksFirst(text string) bool { return strings.Contains(text, ", then run `"+prepareCommand) }

// UnpreparedIn is what text, a refusal that says EnvironmentNotReady or an event made of one, asks to have
// prepared, by the first Command in backquotes there; ok is false when it holds none.
func UnpreparedIn(text string) (u Unprepared, ok bool) {
	_, rest, _ := strings.Cut(text, "`"+prepareCommand)
	command, _, _ := strings.Cut(rest, "`")
	switch args := strings.Fields(command); {
	case len(args) == 3 && args[0] == "--machine":
		return Unprepared{Machine: args[1], Repo: args[2]}, true
	case len(args) == 2 && !strings.HasPrefix(args[0], "-"):
		return Unprepared{Environment: args[0], Repo: args[1]}, true
	}
	return Unprepared{}, false
}

// DefaultPlaypen stands for the default playpen where an environment's name would be: on the record of a
// run no named environment was claimed for, and in what the worklog tells bosun of a project and of a
// preflight. No environment can be named so.
const DefaultPlaypen = "+sandbox"

// MachinesBusy is what a fresh dispatch says when machines of its project's pool could take the run,
// and each of them is at its cap or does not answer (ADR 0033). bosun finds it as EnvironmentFull.
const MachinesBusy = "no machine of its pool is free"

// CheckoutMachineBusy is MachinesBusy for a record with a checkout left, which waits for the machine that
// has it and says nothing of the pool's others.
const CheckoutMachineBusy = "the machine with its checkout is not free"

// WorkerRunning is what a dispatch says when an agent before it, in the run's checkout, is working or
// blocked, so nothing starts in its place. bosun finds it as EnvironmentFull: of a pane on another machine
// it knows no more.
const WorkerRunning = "its worker is still running"

// Needs is the capabilities the labels of an issue add to its project's needs, sorted, each once: what
// follows prefix, in lower case, in each label that starts with it, in any case. An empty prefix reads none.
func Needs(labels []string, prefix string) []string {
	if prefix == "" {
		return nil
	}
	var out []string
	for _, l := range labels {
		if need, ok := strings.CutPrefix(strings.ToLower(l), strings.ToLower(prefix)); ok {
			out = append(out, strings.TrimSpace(need))
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// The starts of the WAITING summaries that say why a record waits.
const (
	QuestionPrefix = "question:" // it asks the developer something
	StuckPrefix    = "stuck:"    // its worker gave up
	StalledPrefix  = "stalled:"  // its agent stopped without moving it
)

// Record keys for facts outside a worker's run (spec §4.5): a triage record closed because its
// issue left triage (which refresh reopens if the issue needs triage again), and a `send` record
// whose reply refresh has read.
const (
	KeyLeftTriage = "left_triage"
	KeyAcked      = "acked"
)

// Answer is the text of a summary by which the developer answers a triage's question on its
// record, without [tracker.TriageAnswerPrefix]; false for any other summary.
func Answer(summary string) (string, bool) {
	rest, ok := strings.CutPrefix(summary, tracker.TriageAnswerPrefix)
	return strings.TrimSpace(rest), ok
}
