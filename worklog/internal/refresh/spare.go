package refresh

import (
	"context"
	"errors"
	"fmt"

	"github.com/firefly-engineering/quartermaster/worklog/internal/dispatch"
	"github.com/firefly-engineering/quartermaster/worklog/internal/environment"
	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
	"github.com/firefly-engineering/quartermaster/worklog/internal/run"
)

// spare is a removed spare checkout, to be dropped from its record.
type spare struct{ id, ws string }

// spares removes the spare checkout of each run that is published, or whose record is finished
// (spec §9.2, ADR 0029): the implementation a rework left unused. One whose record still has a
// fresh dispatch's pane waits for that tab to close, as its agent may be the one that worked
// there.
func (g *gatherer) spares(ctx context.Context, recs []*record.Record, p *Plan) {
	for _, rec := range recs {
		over := rec.State == note.Done || rec.State == note.Dropped || rec.State == note.Todo || rec.Phase == record.PhasePublished
		if rec.SpareWS == "" || !over || rec.Pane != "" && rec.WS != "" || g.silent(rec) {
			continue
		}
		if g.deps().Misplaced(rec, rec.SpareWS) {
			continue // it stays, as Gather warned
		}
		if reason := g.deps().RemoveCheckout(ctx, rec, rec.SpareWS); reason != "" {
			p.skipped = append(p.skipped, Skipped{Item: rec.ID, Reason: reason})
			continue
		}
		g.forget(p, rec, rec.SpareWS)
		p.spares = append(p.spares, spare{rec.ID, rec.SpareWS})
	}
}

// sweep has the environments delete what they keep of runs that no record accounts for (environment.Sweeper).
// The records are read anew for it, those of every state, as a dispatch may have claimed one since Gather's
// were. While one does not read, nothing is known to be unaccounted for.
func (g *gatherer) sweep(ctx context.Context, p *Plan) {
	if g.Run.Store == nil {
		return
	}
	p.warnings = append(p.warnings, g.Environment.Sweep(ctx, func() ([]environment.Checkout, error) {
		recs, err := g.Run.Store.List(nil)
		if err != nil {
			return nil, fmt.Errorf("the records could not all be read: %w", err)
		}
		var out []environment.Checkout
		for _, rec := range recs {
			out = append(out, dispatch.CheckoutsOf(rec)...)
		}
		return out, nil
	})...)
}

// applySpares drops the removed spare checkouts from their records.
func (p Plan) applySpares(tx *record.Tx) (applied []Applied, skipped []Skipped, err error) {
	for _, s := range p.spares {
		r, err := tx.Get(s.id)
		if errors.Is(err, record.ErrNotFound) {
			skipped = append(skipped, Skipped{Item: s.id, Reason: "it is gone since refresh read it"})
			continue
		}
		if err != nil {
			return applied, skipped, err
		}
		if r.SpareWS != s.ws {
			continue
		}
		r.SpareWS = ""
		if err := tx.Update(r); err != nil {
			return applied, skipped, err
		}
		applied = append(applied, Applied{Applied: run.Applied{Item: s.id, From: r.State.String(), To: r.State.String()}, Workspace: s.ws})
	}
	return applied, skipped, nil
}
