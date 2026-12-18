package tools

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/firefly-engineering/quartermaster/internal/rex"
	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
)

// JumpOutput is what Jump focused.
type JumpOutput struct {
	Pane string // the pane focus moved to
	Item string // the work item whose marker records it; "" when jump was given a pane or went back
}

// Jump moves the user's focus in rex (ADR 0014): to the pane target names, a pane id
// (<session_id>/<block_id>) or the id of a work item in the note of date, today's when "", whose
// marker records a pane; or, with back, to where focus was before its last change. It is not an
// MCP tool: an agent has no business moving the user's terminal.
func (d Deps) Jump(ctx context.Context, date, target string, back bool) (JumpOutput, error) {
	rc := rex.New(d.Rex, d.Env)
	if back {
		if target != "" {
			return JumpOutput{}, errors.New("jump: --back takes no target")
		}
		pane, moved, err := rc.FocusBack(ctx)
		if err != nil {
			return JumpOutput{}, fmt.Errorf("jump: %w", err)
		}
		if !moved {
			return JumpOutput{}, errors.New("jump: no earlier focus to go back to")
		}
		return JumpOutput{Pane: pane}, nil
	}

	var out JumpOutput
	switch {
	case strings.Contains(target, "/"):
		out.Pane = target
	case note.ValidID(target):
		_, src, err := d.readDay(date)
		if err != nil {
			return JumpOutput{}, err
		}
		n, _ := note.Parse(src)
		it := n.Item(target)
		switch {
		case it == nil:
			return JumpOutput{}, fmt.Errorf("jump: no work item %q in the note", target)
		case it.Dispatch == nil || it.Dispatch.Pane == "":
			return JumpOutput{}, fmt.Errorf("jump: item %q records no pane: dispatch or send it first", target)
		}
		out.Item, out.Pane = target, it.Dispatch.Pane
	default:
		return JumpOutput{}, fmt.Errorf("jump: %q is neither a pane id (<session_id>/<block_id>) nor an item id", target)
	}
	if err := rc.PaneFocus(ctx, out.Pane); err != nil {
		if rex.Code(err) == rex.PaneNotFound {
			return JumpOutput{}, fmt.Errorf("jump: pane %s is gone (its tab was closed): %w", out.Pane, err)
		}
		return JumpOutput{}, fmt.Errorf("jump: %w", err)
	}
	return out, nil
}
