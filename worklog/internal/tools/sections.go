package tools

import (
	"context"
	"errors"
	"fmt"

	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/dashboard"
	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
)

// daySections are the sections of the day's own records, rendered: a heading and the embed of the
// view of its name. They are Obsidian's: none with its surface off.
func (d Deps) daySections() []string {
	var out []string
	if !d.Config.Shows(config.Obsidian) {
		return out
	}
	for _, name := range note.DaySections {
		out = append(out, dashboard.Section(name))
	}
	return out
}

// addDaySections adds to src, parsed as n, each day section it lacks: after the one before it, the
// first after the objectives, else the status line, else the title.
func addDaySections(n *note.Note, src []byte) (*note.Note, []byte, error) {
	at := n.Title.End
	switch {
	case n.Objectives != nil:
		at = n.Objectives.End
	case n.Status != nil:
		at = n.Status.End
	}
	for _, name := range note.DaySections {
		if n.DaySection(name) == nil {
			var err error
			src = note.InsertBlock(src, at, []byte(dashboard.Section(name)))
			if n, err = reparse(src); err != nil {
				return nil, nil, err
			}
		}
		at = n.DaySection(name).End
	}
	return n, src, nil
}

// DaySectionsInput is day_sections' input.
type DaySectionsInput struct {
	Date string `json:"date" jsonschema:"the note's date, YYYY-MM-DD"`
}

// DaySectionsOutput is day_sections' result.
type DaySectionsOutput struct {
	JournalWritten
}

// daySectionsAdd adds the day sections to the note of a date that lacks them: how a note written
// before them gains them, as nothing else touches an earlier day's note.
func (d Deps) daySectionsAdd(ctx context.Context, in DaySectionsInput) (DaySectionsOutput, error) {
	if err := d.Config.CheckSurface(config.Obsidian); err != nil {
		return DaySectionsOutput{}, fmt.Errorf("day_sections: %w, and the sections only embed its views", err)
	}
	if in.Date == "" {
		return DaySectionsOutput{}, errors.New("name the note's date, YYYY-MM-DD: day_open adds the sections to today's")
	}
	_, w, err := d.write(ctx, in.Date, "day_sections", func(n *note.Note, src []byte, _ note.Renderer) ([]byte, string, error) {
		_, out, err := addDaySections(n, src)
		return out, "add the day's sections", err
	})
	if err != nil {
		return DaySectionsOutput{}, err
	}
	return DaySectionsOutput{JournalWritten: w}, nil
}
