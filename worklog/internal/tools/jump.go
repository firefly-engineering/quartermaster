package tools

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/firefly-engineering/quartermaster/internal/rex"
	"github.com/firefly-engineering/quartermaster/worklog/internal/dispatch"
	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
	"github.com/firefly-engineering/quartermaster/worklog/internal/send"
)

// JumpOutput is what Jump focused.
type JumpOutput struct {
	Pane string // the pane focus moved to
	Item string // the record that records it; "" when jump was given a pane or went back
	// Machine is the other machine the pane is on, "" for this one: focus moved in its session there,
	// and a Rex window here shows it only while it shows that session.
	Machine string
	// Unfocused is why focus did not move, on a Machine that could not be asked; "" when it did.
	Unfocused string
}

// String says where focus went, or where the pane is.
func (o JumpOutput) String() string {
	where := o.Pane
	if o.Item != "" {
		where = fmt.Sprintf("%s (%s)", o.Item, o.Pane)
	}
	session, _, _ := strings.Cut(o.Pane, "/")
	switch {
	case o.Machine == "":
		return where
	case o.Unfocused != "":
		return fmt.Sprintf("%s: it is in session %s on machine %s, which could not be asked to focus it: %s", where, session, o.Machine, o.Unfocused)
	}
	return fmt.Sprintf("%s in session %s on machine %s: go to that session in Rex if no window shows it", where, session, o.Machine)
}

// Jump moves the user's focus in rex (ADR 0014): to the pane target names, a pane id
// (<session_id>/<block_id>), on machine when that is not "", or the id of a record whose `pane` is recorded; date is accepted and
// ignored, as records are not dated; or, with back, to where focus was before its last change
// on this machine. A pane on another machine is focused by its own rex; when that cannot be asked, the
// output says where the pane is, which is no error. It is not an
// MCP tool: an agent has no business moving the user's terminal.
func (d Deps) Jump(ctx context.Context, date, machine, target string, back bool) (JumpOutput, error) {
	if back {
		if target != "" || machine != "" {
			return JumpOutput{}, errors.New("jump: --back takes no target and no machine")
		}
		pane, moved, err := d.Host.Rex.FocusBack(ctx)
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
		if d.Config.Elsewhere(machine) {
			if _, ok := d.Config.Machine[machine]; !ok {
				return JumpOutput{}, fmt.Errorf("jump: the configuration has no [machine.%s]", machine)
			}
			out.Machine = machine
		}
	case machine != "":
		return JumpOutput{}, errors.New("jump: --machine goes with a pane id: a record says its own")
	case record.CheckID(target) == nil:
		if _, err := d.vault(); err != nil {
			return JumpOutput{}, err
		}
		r, err := d.records().Get(target)
		switch {
		case errors.Is(err, record.ErrNotFound):
			return JumpOutput{}, fmt.Errorf("jump: no record %q", target)
		case err != nil:
			return JumpOutput{}, fmt.Errorf("jump: %w", err)
		case r.Pane == "":
			return JumpOutput{}, fmt.Errorf("jump: record %q records no pane: dispatch or send it first", target)
		}
		if d.paneAway(r) {
			out.Machine = r.PaneMachine
		}
		out.Item, out.Pane = target, r.Pane
	default:
		return JumpOutput{}, fmt.Errorf("jump: %q is neither a pane id (<session_id>/<block_id>) nor a record id", target)
	}
	at := dispatch.NewServers(d.Host.Rex, dispatch.Rexes(d.Machines)).On(out.Machine)
	if err := at.Rex.PaneFocus(ctx, out.Pane); err != nil {
		switch {
		case rex.Code(err) == rex.PaneNotFound && out.Machine != "":
			return JumpOutput{}, fmt.Errorf("jump: pane %s is gone from machine %s (its tab was closed): %w", out.Pane, out.Machine, err)
		case rex.Code(err) == rex.PaneNotFound:
			return JumpOutput{}, fmt.Errorf("jump: pane %s is gone (its tab was closed): %w", out.Pane, err)
		case out.Machine != "" && ctx.Err() == nil:
			out.Unfocused = err.Error()
			return out, nil
		}
		return JumpOutput{}, fmt.Errorf("jump: %w", err)
	}
	return out, nil
}

// ClickJump is a ▶ on a record that waits in its pane (record.JumpsToPane): it focuses the
// pane, as Jump does, instead of the send the ▶ otherwise is. It reports false, having done
// nothing, for any other record, one whose pane is gone, and an input it cannot place, which the
// send then refuses as it does. Like the send it checks vault, date and id, since any web page
// can open the ▶'s URI.
func (d Deps) ClickJump(ctx context.Context, vault, date, id string) (JumpOutput, bool, error) {
	own, err := d.vault()
	if err != nil || !send.SameDir(vault, own) || !note.IsDate(date) || record.CheckID(id) != nil {
		return JumpOutput{}, false, nil
	}
	r, err := d.records().Get(id)
	if err != nil || !r.JumpsToPane() {
		return JumpOutput{}, false, nil
	}
	out, err := d.Jump(ctx, date, "", id, false)
	if rex.Code(err) == rex.PaneNotFound {
		return JumpOutput{}, false, nil
	}
	return out, err == nil, err
}
