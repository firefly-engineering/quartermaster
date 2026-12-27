// Package decision is the decision module (ADR 0030, docs/spec.md §9.4): [Module.Ask] puts one
// fixed question with fixed options to the configured backend, [Gemini] (the Decisions API over
// net/http) or [Claude] (a one-shot of the claude command), under a cap, and returns an option
// with its probability or no answer with its cause.
//
// ledger.go counts the month's dollars and the day's calls against the caps in a state file,
// before each call is made.
//
// The input a decision is asked about is hostile, and so is the reply: an answer is one of the
// caller's options with its probability, never text a model or a server wrote, and every
// failure is no answer, on which the caller's own default applies. The package holds no
// decision of its own (run's decide.go asks them).
//
// Like every package but main, this one reads neither the environment nor the cwd.
package decision

import (
	"context"
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/firefly-engineering/quartermaster/internal/command"
)

// DefaultTimeout is how long a decision may take when Module.Timeout is 0.
const DefaultTimeout = time.Minute

// Decision is one fixed question. Nothing in it may come from the input: a backend tells the
// model that the question is trusted and the input is not.
type Decision struct {
	Name     string // names it for its caller and on a record; no model sees it
	Question string
	Options  []Option // 2 to 255
	// Threshold is the least probability, above 0 and at most 1, an answer needs.
	Threshold float64
}

// Option is a possible answer.
type Option struct {
	ID          string // what Answer.Option returns
	Description string // when it is the right one
}

// Cause is why there is no answer; "" is an answer.
type Cause string

const (
	Off    Cause = "off"    // no backend is configured
	Capped Cause = "capped" // the backend's cap is reached, or the call may pass it
	Unsure Cause = "unsure" // the likeliest option is under the decision's threshold
	Failed Cause = "failed" // the backend failed, timed out or replied with something else
)

// Answer is a decision's outcome: an option, or none and why.
type Answer struct {
	Option      string  // one of the decision's option ids, "" for no answer
	Probability float64 // the option's own, at least the threshold
	Backend     string  // the backend configured, whether it answered or not; "" when Off
	Cause       Cause
	// Reason says why there is no answer, in one line for the developer. It holds no text of the
	// input, of a reply or of a command's output, and never the API key.
	Reason string
}

// OK reports whether there is an answer.
func (a Answer) OK() bool { return a.Cause == "" }

// Module asks decisions of one backend. The zero Module has none and answers nothing.
type Module struct {
	Backend Backend // a *Gemini or a *Claude; nil is off
	// StateFile is where what was spent is counted, shared by every process that names it.
	StateFile string
	Timeout   time.Duration    // of a whole decision; DefaultTimeout when 0
	Now       func() time.Time // time.Now when nil
}

// Backend is a model that answers: *Gemini or *Claude.
type Backend interface {
	// Name is the backend's in the config and in an Answer.
	Name() string
	// ask puts d to the model, counting in l what the call may cost before it is made. Its
	// error is a reason, fit for Answer.Reason; a cappedError is a cap's.
	ask(ctx context.Context, l ledger, d Decision, input string) (reply, error)
}

// reply is a model's answer as it came, not yet checked against the decision.
type reply struct {
	Choice        string              `json:"choice"`
	Probabilities map[string]*float64 `json:"probabilities"` // by option id; a null is a nil
}

// cappedError is a call that was not made because of a cap.
type cappedError string

func (e cappedError) Error() string { return string(e) }

// Ask puts d to the backend, with input as what the question is about, and returns the option
// chosen or no answer. It never fails otherwise.
func (m Module) Ask(ctx context.Context, d Decision, input string) Answer {
	if m.Backend == nil {
		return Answer{Cause: Off, Reason: "no backend is configured"}
	}
	name := m.Backend.Name()
	none := func(c Cause, err error) Answer {
		return Answer{Backend: name, Cause: c, Reason: name + ": " + err.Error()}
	}
	if err := d.check(input); err != nil {
		return none(Failed, err)
	}
	timeout := m.Timeout
	if timeout <= 0 {
		timeout = DefaultTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if ctx.Err() != nil { // the caller is done: count nothing
		return none(Failed, errors.New("canceled"))
	}
	r, err := m.Backend.ask(ctx, m.ledger(), d, input)
	if capped := cappedError(""); errors.As(err, &capped) {
		return none(Capped, capped)
	}
	if err != nil {
		switch ctx.Err() {
		case context.DeadlineExceeded:
			err = errors.New("timed out")
		case context.Canceled:
			err = errors.New("canceled")
		}
		return none(Failed, err)
	}
	p, err := d.read(r)
	if err != nil {
		return none(Failed, err)
	}
	if p < d.Threshold {
		return none(Unsure, fmt.Errorf("%q at %s is under the threshold %s", r.Choice, number(p), number(d.Threshold)))
	}
	return Answer{Option: r.Choice, Probability: p, Backend: name}
}

// Usage is what the state file counts now.
func (m Module) Usage() (Usage, error) { return m.ledger().usage() }

func (m Module) ledger() ledger {
	now := m.Now
	if now == nil {
		now = time.Now
	}
	return ledger{path: m.StateFile, now: now}
}

// maxOptions is the most options the Decisions API takes in a choice question.
const maxOptions = 255

// check refuses a decision that cannot be asked, and an empty input.
func (d Decision) check(input string) error {
	switch {
	case d.Name == "":
		return errors.New("the decision has no name")
	case strings.TrimSpace(d.Question) == "":
		return errors.New("the decision has no question")
	case !(d.Threshold > 0 && d.Threshold <= 1): // a NaN too
		return errors.New("the decision's threshold is not above 0 and at most 1")
	case len(d.Options) < 2 || len(d.Options) > maxOptions:
		return fmt.Errorf("the decision has %d options, want 2 to %d", len(d.Options), maxOptions)
	case strings.TrimSpace(input) == "":
		return errors.New("the input is empty")
	}
	seen := map[string]bool{}
	for _, o := range d.Options {
		if o.ID == "" || strings.TrimSpace(o.Description) == "" {
			return errors.New("an option of the decision has no id or no description")
		}
		if seen[o.ID] {
			return fmt.Errorf("the decision has the option %q twice", o.ID)
		}
		seen[o.ID] = true
	}
	return nil
}

// sumSlack is how far from 1 a reply's probabilities may sum: they come rounded.
const sumSlack = 0.05

// read is the probability of the option r chose. A reply is hostile: it must give each of d's
// options and no other a probability, together summing to 1, and choose the likeliest.
func (d Decision) read(r reply) (float64, error) {
	if len(r.Probabilities) != len(d.Options) {
		return 0, errors.New("the reply does not give each option a probability")
	}
	var chosen *float64
	var sum, top float64
	for _, o := range d.Options {
		p := r.Probabilities[o.ID]
		if p == nil {
			return 0, errors.New("the reply does not give each option a probability")
		}
		if !(*p >= 0 && *p <= 1) { // a NaN too
			return 0, errors.New("the reply has a probability that is not 0 to 1")
		}
		sum, top = sum+*p, max(top, *p)
		if o.ID == r.Choice {
			chosen = p
		}
	}
	switch {
	case chosen == nil:
		return 0, errors.New("the reply chose an option the decision does not have")
	case math.Abs(sum-1) > sumSlack:
		return 0, errors.New("the reply's probabilities do not sum to 1")
	case *chosen < top:
		return 0, errors.New("the reply did not choose its likeliest option")
	}
	return *chosen, nil
}

func number(f float64) string { return strconv.FormatFloat(f, 'g', 4, 64) }

// Program is a configured command: an argv, never a shell line.
type Program struct {
	Argv     []string
	LookPath func(string) (string, error) // finds Argv[0]; nil needs an absolute path
	Env      []string                     // the whole environment it runs with
}

// path is the program's executable.
func (p Program) path() (string, error) {
	switch {
	case len(p.Argv) == 0 || p.Argv[0] == "":
		return "", errors.New("the command is empty")
	case p.LookPath != nil:
		return p.LookPath(p.Argv[0])
	case !filepath.IsAbs(p.Argv[0]):
		return "", fmt.Errorf("%s is not an absolute path", p.Argv[0])
	}
	return p.Argv[0], nil
}

const (
	maxReply  = 1 << 20         // the most bytes read of a reply or of a command's output
	waitDelay = 2 * time.Second // how long a killed command's descendants may hold its output
)

// call is the run of p's executable at path, with args after its own.
func (p Program) call(path string, args ...string) command.Call {
	return command.Call{Path: path, Env: p.Env, Args: append(p.Argv[1:len(p.Argv):len(p.Argv)], args...),
		WaitDelay: waitDelay, MaxOutput: maxReply}
}
