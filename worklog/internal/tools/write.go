package tools

import (
	"bytes"
	"context"
	"fmt"
	"time"

	"github.com/firefly-engineering/quartermaster/worklog/internal/engine"
	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
)

// Written is what a write tool returns besides the units it changed.
type Written struct {
	Path      string `json:"path" jsonschema:"the note's path"`
	Changed   bool   `json:"changed" jsonschema:"false when the note already read so and nothing was written"`
	Committed bool   `json:"committed" jsonschema:"the change was committed as one jj change"`
	Skipped   string `json:"skipped,omitempty" jsonschema:"why the change was not committed"`
}

// JournalWritten is what every journal-writing tool returns besides the units it changed.
type JournalWritten struct {
	Written
	Opened bool `json:"opened,omitempty" jsonschema:"today's journal did not exist and this write opened it first, as day_open does"`
}

// edit is a write tool's one change to a note: n parsed from src, and r renders its units.
type edit func(n *note.Note, src []byte, r note.Renderer) (out []byte, headline string, err error)

// write runs e on the note of date, today (UTC) when "", through the engine as tool. When
// today's journal does not exist yet (or is empty), it opens it first as day_open does and
// applies e in the same mutation and commit. An explicit date other than today with no journal
// is refused.
func (d Deps) write(ctx context.Context, date, tool string, e edit) (engine.Result, JournalWritten, error) {
	vault, err := d.vault()
	if err != nil {
		return engine.Result{}, JournalWritten{}, err
	}
	if date == "" {
		date = d.today().Format(time.DateOnly)
	}
	if !note.IsDate(date) {
		return engine.Result{}, JournalWritten{}, fmt.Errorf("not a date: %q, want YYYY-MM-DD", date)
	}
	id, err := d.shellCommandID(vault)
	if err != nil {
		return engine.Result{}, JournalWritten{}, err
	}
	r := note.Renderer{Vault: d.Config.Vault.Name, Date: date, CommandID: id}
	var opened bool
	res, err := d.engine().Mutate(ctx, date, tool, func(n *note.Note, src []byte) ([]byte, string, error) {
		opened = false
		if n == nil {
			var err error
			if n, src, err = d.lazyOpen(date); err != nil {
				return nil, "", err
			}
			opened = true
		}
		return e(n, src, r)
	})
	if err != nil {
		return engine.Result{}, JournalWritten{}, err
	}
	return res, JournalWritten{
		Written: Written{Path: res.Path, Changed: res.Changed, Committed: res.Committed, Skipped: res.Skipped},
		Opened:  opened,
	}, nil
}

// clock is the time a write records, HH:MM UTC: at when given, else the clock's.
func (d Deps) clock(at string) (string, error) {
	if at == "" {
		return d.today().Format(note.ClockLayout), nil
	}
	if t, err := time.Parse(note.ClockLayout, at); err != nil || t.Format(note.ClockLayout) != at {
		return "", fmt.Errorf("at %q: want HH:MM, UTC", at)
	}
	return at, nil
}

// reparse parses a source an edit has spliced, which must parse as the engine's would.
func reparse(src []byte) (*note.Note, error) { return parsed(note.Parse(src)) }

// parsed is a reparse's result.
func parsed(n *note.Note, err error) (*note.Note, error) {
	if err != nil {
		return nil, fmt.Errorf("the edit would leave a note that does not parse: %w", err)
	}
	return n, nil
}

// lineEnd is the offset past the newline ending the line at off.
func lineEnd(src []byte, off int) int {
	if i := bytes.IndexByte(src[off:], '\n'); i >= 0 {
		return off + i + 1
	}
	return len(src)
}
