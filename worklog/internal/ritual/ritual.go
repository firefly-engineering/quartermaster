// Package ritual checks the rituals of worklog.toml and keeps a record for each (ADR 0019,
// ADR 0021).
//
// A ritual's check is an argv a [Runner] runs with its stdout discarded: exit 0 means fine,
// anything else, a timeout or a check that never started means due. Only a short line of the
// check's stderr reaches the record, since a check may print a credential to stdout; stdout is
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
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/firefly-engineering/quartermaster/internal/command"
	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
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

// Apply writes states, the result of CheckAll(rs), into tx as records, one per ritual
// (ADR 0021): kind `ritual`, id `ritual-<name>`, titled `<name> (<scope>): <action>`. A due
// ritual with no record gets a `TODO` one, with its reason as the summary and `run`, the ▶ URL,
// when its action is an argv; a due one whose record is done reopens it (a dropped one is the developer's to reopen); an open
// record of a due ritual keeps its state and takes the new reason. A ritual whose check passed
// moves its open record to `DONE`, and one with no record, or a settled one, writes nothing. A
// record of a ritual no longer configured stays as it is. runURL gives the ▶ URL of a ritual
// record by its id, "" for none (a vault with no Shell commands id); nil makes none and leaves
// the one a record has (Obsidian's surface is off). It returns a line for each
// record it changed.
func Apply(tx *record.Tx, date string, rs []config.Ritual, states []State, runURL func(id string) string) ([]string, error) {
	if len(rs) != len(states) {
		return nil, fmt.Errorf("%d rituals but %d states", len(rs), len(states))
	}
	var changes []string
	for i, st := range states {
		id := note.RitualID(rs[i].Name)
		r, err := tx.Get(id)
		switch {
		case errors.Is(err, record.ErrNotFound):
			r = nil
		case err != nil:
			return nil, err
		case r.Kind != record.KindRitual:
			return nil, fmt.Errorf("%s is a record of kind %q: the id of a ritual's record is its own", id, r.Kind)
		}
		var was *record.Record
		if r != nil {
			was = r.Clone()
		}
		settled := r != nil && !r.Open()
		title := Title(rs[i])
		verb := "done"
		switch {
		case st.Due:
			verb = "due"
			if r == nil {
				r = &record.Record{ID: id, Kind: record.KindRitual, State: note.Todo, Created: date}
			} else if settled {
				if r.State == note.Dropped {
					continue // the developer's to reopen
				}
				if err := r.Reopen(record.ByRituals, false); err != nil {
					return nil, fmt.Errorf("%s: %w", id, err)
				}
			}
			r.Title = title
			r.SetSummary(st.Why)
			switch {
			case len(rs[i].Action.Argv) == 0:
				r.Run = ""
			case runURL != nil:
				r.Run = runURL(id)
			}
		case r != nil && !settled:
			if err := r.Move(note.Done, passed, date); err != nil {
				return nil, fmt.Errorf("%s: %w", id, err)
			}
		default:
			continue
		}
		if was == nil {
			if err := tx.Create(r); err != nil {
				return nil, fmt.Errorf("%s: %w", id, err)
			}
		} else {
			b0, err := was.Bytes()
			if err != nil {
				return nil, err
			}
			b1, err := r.Bytes()
			if err != nil {
				return nil, err
			}
			if bytes.Equal(b0, b1) {
				continue
			}
			if err := tx.Update(r); err != nil {
				return nil, err
			}
		}
		changes = append(changes, id+" "+verb)
	}
	return changes, nil
}

// Title is the title of ritual r's record: its name, its scope and its action as text, on one
// line.
func Title(r config.Ritual) string {
	return strings.Join(strings.Fields(r.Name+" ("+r.Scope+"): "+ActionText(r.Action)), " ")
}
