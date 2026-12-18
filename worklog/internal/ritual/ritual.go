// Package ritual checks the rituals of worklog.toml and keeps their items in the note's
// *Rituals* section (ADR 0019).
//
// A ritual's check is an argv a [Runner] runs with its stdout discarded: exit 0 means fine,
// anything else, a timeout or a check that never started means due. Only a short line of the
// check's stderr reaches the note, since a check may print a credential to stdout; stdout is
// never read, logged or returned.
//
// Like every package but main, this one reads neither the environment nor the cwd: main gives
// the Runner.
package ritual

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/firefly-engineering/quartermaster/internal/command"
	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
)

// Runner runs argv to the end, discarding its stdout, and returns nil on exit 0. A run that
// exits non-zero returns an error wrapping *command.ExitError; one that never started returns
// the start's error. It stops when ctx is done.
type Runner func(ctx context.Context, argv []string) error

// maxWhy caps the stderr line a due ritual's summary keeps, in runes.
const maxWhy = 120

// State is one ritual's state after its check: the output of `worklog note rituals`.
type State struct {
	Name  string `json:"name" jsonschema:"the ritual's name; its item is ritual-<name>"`
	Scope string `json:"scope" jsonschema:"what a lapse blocks: global, harness:<name> or project:<owner/repo>"`
	Due   bool   `json:"due" jsonschema:"its check failed, timed out or did not start"`
	Why   string `json:"why,omitempty" jsonschema:"when due, one short line: the check's exit, timeout or start failure, with the first line of its stderr; never its stdout"`
}

// Check runs r's check through run, within r's timeout.
func Check(ctx context.Context, run Runner, r config.Ritual) State {
	st := State{Name: r.Name, Scope: r.Scope}
	timeout := time.Duration(r.Timeout)
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	err := run(cctx, r.Check)
	if err == nil {
		return st
	}
	st.Due = true
	switch exit := (*command.ExitError)(nil); {
	case ctx.Err() != nil:
		st.Why = "check canceled"
	case cctx.Err() != nil:
		st.Why = "check timed out after " + timeout.String()
	case errors.As(err, &exit):
		// Only stderr: an ExitError's own text falls back to stdout, which may hold a token.
		st.Why = "check failed"
		if line := firstLine(exit.Stderr); line != "" {
			st.Why += ": " + line
		}
	default:
		st.Why = "check did not start: " + oneLine(err.Error())
	}
	return st
}

// CheckAll runs every ritual's check, concurrently, and returns their states in rs's order. A
// nil run is a start failure for each.
func CheckAll(ctx context.Context, run Runner, rs []config.Ritual) []State {
	if run == nil {
		run = func(context.Context, []string) error { return errors.New("no command runner") }
	}
	out := make([]State, len(rs))
	var wg sync.WaitGroup
	for i, r := range rs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			out[i] = Check(ctx, run, r)
		}()
	}
	wg.Wait()
	return out
}

// firstLine is the first non-blank line of b, one line of single-spaced words, cut to maxWhy.
func firstLine(b []byte) string {
	for line := range bytes.Lines(b) {
		if s := oneLine(string(line)); s != "" {
			return s
		}
	}
	return ""
}

func oneLine(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if utf8.RuneCountInString(s) > maxWhy {
		s = string([]rune(s)[:maxWhy-1]) + "…"
	}
	return s
}

// ActionText is how a ritual's action reads in its item: an argv in a code span, a sentence as
// written.
func ActionText(a config.RitualAction) string {
	if len(a.Argv) == 0 {
		return strings.TrimSpace(a.Text)
	}
	text := strings.Join(a.Argv, " ")
	if strings.Contains(text, "`") {
		return text
	}
	return "`" + text + "`"
}

// passed is the summary of a ritual item closed because its check passed.
const passed = "check passed"

// Apply writes states, the result of CheckAll(rs), into src, a note's source, and returns the
// new source and a line for each item it changed. A due ritual with no item gets a `TODO` one
// in *Rituals*, which the note gains after *Next* when it has none; a due one whose item is
// done or dropped reopens it; an open item of a due ritual keeps its state and takes the new
// reason. A ritual whose check passed moves its open item to `DONE`, and one with no item, or a
// settled one, writes nothing. An item of a ritual no longer configured stays as it is.
func Apply(src []byte, r note.Renderer, rs []config.Ritual, states []State) ([]byte, []string, error) {
	if len(rs) != len(states) {
		return nil, nil, fmt.Errorf("%d rituals but %d states", len(rs), len(states))
	}
	var changes []string
	for i, st := range states {
		n, err := note.Parse(src)
		if err != nil {
			return nil, nil, fmt.Errorf("the note does not parse: %w", err)
		}
		id := note.RitualID(rs[i].Name)
		it := n.Item(id)
		if it != nil && (n.Rituals == nil || !slices.Contains(n.Rituals.Items, it)) {
			return nil, nil, fmt.Errorf("^%s is outside the ## %s section: a ritual's item lives there", id, note.RitualsSection)
		}
		u := note.RitualUnit{Name: st.Name, Scope: st.Scope, Action: ActionText(rs[i].Action), Run: len(rs[i].Action.Argv) > 0}
		was, _ := stateOf(it)
		settled := it != nil && (was == note.Done || was == note.Dropped)
		switch {
		case st.Due:
			u.Icon, u.Summary = note.Todo.Icon(), st.Why
			if it != nil && !settled {
				u.Icon = it.Icon
			}
		case it != nil && !settled:
			u.Icon, u.Summary = note.Done.Icon(), passed
		default:
			continue
		}
		var out []byte
		if it == nil {
			line, err := r.RitualItem(u)
			if err != nil {
				return nil, nil, fmt.Errorf("^%s: %w", id, err)
			}
			out = insert(n, src, r, line)
		} else {
			title, err := r.RitualTitle(u)
			if err != nil {
				return nil, nil, fmt.Errorf("^%s: %w", id, err)
			}
			at := note.Span{Start: it.IconSpan.Start, End: it.Head.End}
			if bytes.Equal(bytes.TrimRight(src[at.Start:at.End], "\n"), bytes.TrimRight(title, "\n")) {
				continue
			}
			out = note.Replace(src, at, title)
		}
		src = out
		verb := "done"
		if st.Due {
			verb = "due"
		}
		changes = append(changes, "^"+id+" "+verb)
	}
	return src, changes, nil
}

func stateOf(it *note.Item) (note.State, bool) {
	if it == nil {
		return 0, false
	}
	return note.StateOf(it.Icon)
}

// insert writes a ritual's list line in *Rituals*, adding the section when the note has none.
func insert(n *note.Note, src []byte, r note.Renderer, line []byte) []byte {
	rs := n.Rituals
	switch {
	case rs == nil:
		return note.InsertBlock(src, sectionAt(n, src), r.RitualsSection(line))
	case rs.List == nil:
		return note.InsertBlock(src, rs.End, line)
	case string(src[rs.List.Start:rs.List.End]) == note.NothingLine:
		return note.Replace(src, *rs.List, line)
	}
	at := rs.List.End
	if at > 0 && src[at-1] != '\n' { // a list ending the note with no final newline
		line = append([]byte("\n"), line...)
	}
	return note.Insert(src, at, line)
}

// sectionAt is where a new *Rituals* section goes: after *Next*, else before the first project,
// Carry-over or Process section, else at the end.
func sectionAt(n *note.Note, src []byte) int {
	switch {
	case n.Next != nil:
		return n.Next.End
	case len(n.Projects) > 0:
		return n.Projects[0].Start
	case n.CarryOver != nil:
		return n.CarryOver.Start
	case n.Process != nil:
		return n.Process.Start
	}
	return len(src)
}
