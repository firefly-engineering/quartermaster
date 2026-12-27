package tools

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
)

// shellCommandsData is the Shell commands plugin's settings, relative to the vault.
var shellCommandsData = filepath.Join(".obsidian", "plugins", "obsidian-shellcommands", "data.json")

// DayOpenInput is day_open's input: none, today is the clock's.
type DayOpenInput struct{}

// DayOpenOutput is day_open's result.
type DayOpenOutput struct {
	Path       string          `json:"path" jsonschema:"the journal's path"`
	Date       string          `json:"date" jsonschema:"today, YYYY-MM-DD, UTC"`
	Previous   string          `json:"previous,omitempty" jsonschema:"the previous note's date, absent when there is none"`
	Status     StatusView      `json:"status"`
	Objectives []ObjectiveView `json:"objectives" jsonschema:"the journal's objectives: for a new one, the previous note's unmet objectives, as written"`
	Prepared   bool            `json:"prepared" jsonschema:"today's note was prepared ahead: it was kept, and gained only the objectives and day sections it lacked"`
	Added      int             `json:"added" jsonschema:"the objectives this open wrote"`
	Committed  bool            `json:"committed" jsonschema:"the note was committed as one jj change"`
	Skipped    string          `json:"skipped,omitempty" jsonschema:"why the note was not committed"`
}

// dayOpen creates today's journal (ADR 0021): the status line and the previous note's unmet
// objectives, the rows not DONE or DROPPED, as written. It holds no Next, bucket or carry-over:
// the open work items are records, and the dashboard shows them. The previous note may be of the
// old layout or a journal. A note prepared ahead, one that exists and holds more than
// whitespace, is kept: it gains the unmet objectives and the day sections it lacks, and its status
// line reads open (openPrepared).
func (d Deps) dayOpen(ctx context.Context, _ DayOpenInput) (DayOpenOutput, error) {
	vault, err := d.vault()
	if err != nil {
		return DayOpenOutput{}, err
	}
	now := d.today()
	today := now.Format(time.DateOnly)

	fresh, prevDate, rows, err := d.freshJournal(vault, now)
	if err != nil {
		return DayOpenOutput{}, err
	}
	r := note.Renderer{Vault: d.Config.Vault.Name, Date: today}
	at := now.Format(note.ClockLayout)

	var prepared bool
	var added int
	res, err := d.engine().Mutate(ctx, today, "day_open", func(n *note.Note, src []byte) ([]byte, string, error) {
		if n == nil { // the engine passes an empty note as nil, as a missing one
			prepared, added = false, len(rows)
			if prevDate == "" {
				return fresh, "open", nil
			}
			return fresh, fmt.Sprintf("open from %s, %d objectives carried", prevDate, len(rows)), nil
		}
		out, headline, a, err := d.openPrepared(n, src, r, prevDate, at, rows)
		prepared, added = true, a
		return out, headline, err
	})
	if err != nil {
		return DayOpenOutput{}, err
	}

	o := DayOpenOutput{
		Path: res.Path, Date: today, Previous: prevDate, Objectives: objectiveViews(res.Note),
		Prepared: prepared, Added: added, Committed: res.Committed, Skipped: res.Skipped,
	}
	if s := res.Note.Status; s != nil {
		o.Status = StatusView{Line: s.Line, Time: s.Time, Label: s.Label, Text: note.Unescape(source(res.Src, s.Span))}
	}
	return o, nil
}

// freshJournal renders a new journal for now's date (UTC), carrying the previous note's unmet
// objectives and setting its status line to open. Both day_open and a lazy open on today's first
// journal write use it, so both produce the same initial journal.
func (d Deps) freshJournal(vault string, now time.Time) (fresh []byte, prevDate string, rows [][]byte, err error) {
	today := now.Format(time.DateOnly)
	prevDate, prevSrc, err := previousNote(vault, today)
	if err != nil {
		return nil, "", nil, err
	}
	if prevDate != "" {
		prev, err := note.Parse(prevSrc)
		if err != nil {
			return nil, "", nil, fmt.Errorf("the previous note %s.md does not parse, so its unmet objectives "+
				"cannot all be collected; fix it first: %w", prevDate, err)
		}
		rows = unmetObjectives(prev, prevSrc)
	}
	r := note.Renderer{Vault: d.Config.Vault.Name, Date: today}
	fresh, err = r.Journal(note.Journal{
		Date: today, Previous: prevDate, Rows: rows, Day: d.daySections(),
		Status: note.StatusUnit{Time: now.Format(note.ClockLayout), Label: openLabel, Text: openStatus(prevDate, len(rows))},
	})
	if err != nil {
		return nil, "", nil, err
	}
	return fresh, prevDate, rows, nil
}

// noJournalErr is the refusal for writing to a missing journal of a date other than today.
func noJournalErr(date, today string) error {
	return fmt.Errorf("no journal for %s: only today (%s) is opened automatically", date, today)
}

// lazyOpen renders and parses a fresh journal for date when date is today (UTC), as day_open
// does. Any other date is refused: a past or future day is never created as a side effect.
func (d Deps) lazyOpen(date string) (*note.Note, []byte, error) {
	now := d.today()
	today := now.Format(time.DateOnly)
	if date != today {
		return nil, nil, noJournalErr(date, today)
	}
	vault, err := d.vault()
	if err != nil {
		return nil, nil, err
	}
	fresh, _, _, err := d.freshJournal(vault, now)
	if err != nil {
		return nil, nil, err
	}
	n, err := reparse(fresh)
	if err != nil {
		return nil, nil, err
	}
	return n, fresh, nil
}

// unmetObjectives are the objectives rows of prev, parsed from src, whose progress is not DONE
// or DROPPED, each whole line as written.
func unmetObjectives(prev *note.Note, src []byte) [][]byte {
	if prev.Objectives == nil {
		return nil
	}
	var rows [][]byte
	for _, o := range prev.Objectives.Rows {
		if !open(o.Icon) {
			continue
		}
		row := append([]byte(nil), src[o.Start:o.End]...)
		if !bytes.HasSuffix(row, []byte("\n")) {
			row = append(row, '\n')
		}
		rows = append(rows, row)
	}
	return rows
}

// objectiveViews are the rows of n's objectives table, empty when it has none.
func objectiveViews(n *note.Note) []ObjectiveView {
	out := []ObjectiveView{}
	if n == nil || n.Objectives == nil {
		return out
	}
	for _, o := range n.Objectives.Rows {
		out = append(out, ObjectiveView{Line: o.Line, Objective: o.Objective, DoneWhen: o.DoneWhen, Progress: o.Progress, State: stateName(o.Icon)})
	}
	return out
}

// openPrepared opens n, today's note prepared ahead, from src: it adds each of rows, the previous
// note's unmet objectives (of date prev), that n does not hold yet, by its objective's text
// without a refined stamp, after its last row, and, for Obsidian, the day sections it lacks (addDaySections),
// and rewrites its status line as open at clock, HH:MM. A note with no objectives table gains
// one after its status line. Nothing else is written: the Parts and the front matter stay as
// prepared. A note open already, which lacks nothing, stays as it is.
func (d Deps) openPrepared(n *note.Note, src []byte, r note.Renderer, prev, clock string, rows [][]byte) ([]byte, string, int, error) {
	held := map[string]bool{}
	if n.Objectives != nil {
		for _, o := range n.Objectives.Rows {
			held[note.StripRefined(o.Objective)] = true
		}
	}
	var add []byte
	added := 0
	for _, row := range rows {
		o, err := objectiveRow(row)
		if err != nil {
			return nil, "", 0, err
		}
		if held[note.StripRefined(o.Objective)] {
			continue
		}
		held[note.StripRefined(o.Objective)] = true
		add = append(add, row...)
		added++
	}

	out := src
	if added > 0 { // the objectives come after the status line: splice them first
		switch obj := n.Objectives; {
		case obj != nil && obj.Table != nil:
			after := 0
			if len(obj.Rows) > 0 {
				after = obj.Rows[len(obj.Rows)-1].End
			}
			out = note.InsertRow(out, *obj.Table, after, obj.Blank, add)
		case obj != nil:
			out = note.InsertBlock(out, obj.End, []byte(objectivesHeader+string(add)))
		default:
			at := n.Title.End
			if n.Status != nil {
				at = n.Status.End
			}
			out = note.InsertBlock(out, at, []byte("## Objectives\n\n"+objectivesHeader+string(add)))
		}
	}
	m, err := reparse(out)
	if err != nil {
		return nil, "", 0, err
	}
	if d.Config.Shows(config.Obsidian) {
		if m, out, err = addDaySections(m, out); err != nil {
			return nil, "", 0, err
		}
	}
	if bytes.Equal(out, src) && n.Status != nil && n.Status.Label == openLabel {
		return src, "already open", 0, nil
	}
	line, err := r.Status(note.StatusUnit{Time: clock, Label: openLabel, Text: preparedStatus(prev, added)})
	if err != nil {
		return nil, "", 0, err
	}
	if m.Status == nil {
		out = note.InsertBlock(out, m.Title.End, line)
	} else {
		out = note.Replace(out, m.Status.Span, line)
	}

	headline := "open the prepared note"
	if prev != "" {
		headline = fmt.Sprintf("open the prepared note from %s, %d objectives added", prev, added)
	}
	return out, headline, added, nil
}

// openLabel is the status line's label of a day just opened.
const openLabel = "open"

// objectivesHeader is an objectives table's header and delimiter rows.
const objectivesHeader = "| Objective | Done when | Progress |\n|---|---|---|\n"

// objectiveRow parses row, one objectives table row as written, by the note parser.
func objectiveRow(row []byte) (note.Objective, error) {
	n, err := reparse([]byte("# Worklog — 2000-01-01\n\n## Objectives\n\n" + objectivesHeader + string(row)))
	if err != nil {
		return note.Objective{}, err
	}
	if n.Objectives == nil || len(n.Objectives.Rows) != 1 {
		return note.Objective{}, fmt.Errorf("objectives row %q does not parse as one row", row)
	}
	return n.Objectives.Rows[0], nil
}

// preparedStatus is the status text of a note prepared ahead, once opened.
func preparedStatus(prev string, added int) string {
	switch {
	case prev == "":
		return "Opened the note prepared ahead. No previous note."
	case added == 0:
		return "Opened the note prepared ahead, from " + prev + ": it already holds every unmet objective."
	case added == 1:
		return "Opened the note prepared ahead, from " + prev + ": 1 unmet objective carried."
	}
	return "Opened the note prepared ahead, from " + prev + ": " + strconv.Itoa(added) + " unmet objectives carried."
}

// openStatus is the new journal's status text.
func openStatus(prev string, rows int) string {
	if prev == "" {
		return "Opened. No previous note: set the day's objectives."
	}
	switch rows {
	case 0:
		return "Opened from " + prev + ", which left no objective unmet: set the day's objectives."
	case 1:
		return "Opened from " + prev + ": 1 unmet objective carried, then set the day's objectives. The open work is on the dashboard."
	}
	return "Opened from " + prev + ": " + strconv.Itoa(rows) +
		" unmet objectives carried, then set the day's objectives. The open work is on the dashboard."
}

// previousNote finds the latest dated note in vault before today, `YYYY-MM-DD.md`, and returns
// its date and source. An empty or whitespace-only note counts as missing, as the engine
// counts it. date is "" when there is none.
func previousNote(vault, today string) (date string, src []byte, err error) {
	entries, err := os.ReadDir(vault)
	if err != nil {
		return "", nil, err
	}
	// ReadDir sorts by name, and a YYYY-MM-DD name sorts by date: walk back from the end.
	for i := len(entries) - 1; i >= 0; i-- {
		e := entries[i]
		name, ok := strings.CutSuffix(e.Name(), ".md")
		if !ok || !e.Type().IsRegular() || !note.IsDate(name) || name >= today {
			continue
		}
		b, err := os.ReadFile(filepath.Join(vault, e.Name()))
		if err != nil {
			return "", nil, err
		}
		if !note.Empty(b) {
			return name, b, nil
		}
	}
	return "", nil, nil
}

// shellCommandID is the ▶ links' command id from the vault's Shell commands settings, "" when the
// plugin is not set up or Obsidian's surface is off: nothing written then has a ▶ link. Every ▶ link
// is made from it.
func (d Deps) shellCommandID(vault string) (string, error) {
	if !d.Config.Shows(config.Obsidian) {
		return "", nil
	}
	b, err := os.ReadFile(filepath.Join(vault, shellCommandsData))
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	id, _ := note.ShellCommandID(b)
	return id, nil
}

// DayReadInput is day_read's input.
type DayReadInput struct {
	Date string `json:"date,omitempty" jsonschema:"the note's date, YYYY-MM-DD; today (UTC) when absent"`
	Repo string `json:"repo,omitempty" jsonschema:"filter to one project, owner/repo: only its open records and journal section; status and objectives stay, bosun, carry_over and process are dropped"`
}

// DayReadOutput is day_read's result.
type DayReadOutput struct {
	Path     string           `json:"path" jsonschema:"the journal's path; empty when today has no journal"`
	Note     *NoteView        `json:"note" jsonschema:"null when today has no journal yet: the records are still listed. Otherwise every unit the parser could place. A journal holds the status, objectives and Parts; a note of the old layout, read for history with date, holds its buckets, Next and carry-over too"`
	Errors   []ParseErrorView `json:"errors" jsonschema:"the units it could not, by line; empty when the note parses"`
	Records  []RecordView     `json:"records" jsonschema:"the open records, now, whatever the date: those in Next first, by rank, then by project and id; a ticked manual action is not open"`
	Warnings []string         `json:"warnings,omitempty" jsonschema:"a file of items/ that is no record, and was skipped"`
}

// dayRead returns the day's journal as structured data, with what failed to parse, and the open
// records. It never writes. A note of the old layout is read for history. The records need no
// journal: today's missing one is a null note, not an error (ADR 0021); a missing journal of a
// date asked for by name is an error.
func (d Deps) dayRead(_ context.Context, in DayReadInput) (DayReadOutput, error) {
	if in.Repo != "" && !note.ValidRepo(in.Repo) {
		return DayReadOutput{}, fmt.Errorf("repo %q: want owner/repo", in.Repo)
	}
	out := DayReadOutput{Errors: []ParseErrorView{}, Records: []RecordView{}}
	path, src, err := d.readDay(in.Date)
	switch {
	case errors.Is(err, errNoNote) && in.Date == "":
		// No journal today: the records alone.
	case err != nil:
		return DayReadOutput{}, err
	default:
		n, perr := note.Parse(src)
		v := view(n, src)
		if in.Repo != "" {
			filterNoteView(&v, in.Repo)
		}
		out.Path, out.Note, out.Errors = path, &v, parseErrors(perr)
	}
	rs, err := openRecords(d.records())
	if err != nil {
		out.Warnings = append(out.Warnings, "records skipped: "+err.Error())
	}
	if in.Repo != "" {
		rs = slices.DeleteFunc(rs, func(r *record.Record) bool {
			return !strings.EqualFold(r.Repo, in.Repo)
		})
	}
	if out.Records, err = recordViews(rs); err != nil {
		return DayReadOutput{}, err
	}
	return out, nil
}

// errNoNote is the error of reading a day whose journal is missing or empty.
var errNoNote = errors.New("no note")

// readDay is the note of date, YYYY-MM-DD, today's when it is "": its path and its source. A
// missing or empty note is an error.
func (d Deps) readDay(date string) (path string, src []byte, err error) {
	vault, err := d.vault()
	if err != nil {
		return "", nil, err
	}
	if date == "" {
		date = d.today().Format(time.DateOnly)
	}
	if !note.IsDate(date) {
		return "", nil, fmt.Errorf("not a date: %q, want YYYY-MM-DD", date)
	}
	path = filepath.Join(vault, date+".md")
	src, err = os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) || err == nil && note.Empty(src) {
		return "", nil, fmt.Errorf("%w for %s at %s", errNoNote, date, path)
	}
	if err != nil {
		return "", nil, err
	}
	return path, src, nil
}
