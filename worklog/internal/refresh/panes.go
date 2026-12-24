package refresh

import (
	"context"
	"errors"

	"github.com/firefly-engineering/quartermaster/internal/rex"
	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
)

// What a change to a record's `blocked` key says, in Applied.Blocked.
const (
	paneBlocked   = "blocked"
	paneUnblocked = "unblocked"
)

// paneOp is a change to what a record says of its pane: `blocked`, and the pane itself when
// drop. pane is the one read, which Apply checks again.
type paneOp struct {
	id, pane      string
	blocked, drop bool
}

// panes keeps each record's `blocked` key as rex reports its pane, so the dashboard's *Waiting on
// you* shows an agent at a prompt (the same fact attention lists as in_session). It plans only a
// change. It also drops the pane of a refused publish whose tab is closed, as its ▶ would jump
// to it. A rex failure leaves every record as it is, with a warning.
func (g *gatherer) panes(ctx context.Context, recs []*record.Record, p *Plan) {
	var marked []*record.Record
	for _, rec := range recs {
		if rec.Pane != "" || rec.Blocked {
			marked = append(marked, rec)
		}
	}
	if len(marked) == 0 {
		return
	}
	agents, err := g.agents(ctx)
	if err != nil {
		p.warnings = append(p.warnings, "which panes are blocked was not read: rex: "+err.Error())
		return
	}
	byPane := map[string]rex.Agent{}
	for _, a := range agents {
		byPane[a.Pane] = a
	}
	for _, rec := range marked {
		a, found := byPane[rec.Pane]
		op := paneOp{id: rec.ID, pane: rec.Pane, blocked: rec.Open() && found && a.IsBlocked()}
		if !found && rec.Pane != "" && rec.State == note.Waiting && rec.Publish == record.PublishRefused {
			_, err := g.Rex.PaneGet(ctx, rec.Pane)
			op.drop = rex.Code(err) == rex.PaneNotFound
		}
		if op.blocked != rec.Blocked || op.drop {
			p.panes = append(p.panes, op)
		}
	}
}

// applyPanes makes the planned pane changes, on the records as the moves left them: one whose
// pane changed meanwhile, by another writer or by a move, is left to the next refresh.
func (p Plan) applyPanes(tx *record.Tx) (applied []Applied, skipped []Skipped, err error) {
	for _, op := range p.panes {
		r, err := tx.Get(op.id)
		if errors.Is(err, record.ErrNotFound) {
			continue
		}
		if err != nil {
			skipped = append(skipped, Skipped{Item: op.id, Reason: err.Error()})
			continue
		}
		if r.Pane != op.pane || op.blocked && !r.Open() {
			continue
		}
		a := Applied{Item: r.ID, From: r.State.String(), To: r.State.String()}
		if r.Ref != (note.Ref{}) {
			a.Ref = r.Ref.String()
		}
		if r.Blocked != op.blocked {
			a.Blocked = paneUnblocked
			if op.blocked {
				a.Blocked = paneBlocked
			}
			r.Blocked = op.blocked
		}
		if op.drop {
			a.Pane, r.Pane = r.Pane, ""
		}
		if a.Blocked == "" && a.Pane == "" {
			continue
		}
		if err := tx.Update(r); err != nil {
			return applied, skipped, err
		}
		applied = append(applied, a)
	}
	return applied, skipped, nil
}
