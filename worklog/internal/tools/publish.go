package tools

import (
	"context"
	"errors"

	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
	"github.com/firefly-engineering/quartermaster/worklog/internal/refresh"
)

// Publish is `worklog publish <id>` (spec §9.2): the publisher on one record whose sandboxed run
// awaits publication or a review, or was refused, past the deny, size and verdict gates when
// force is set. Not a tool: forcing is the developer's call, never an agent's.
func (d Deps) Publish(ctx context.Context, date, id string, force bool) (refresh.Applied, error) {
	return d.publishWith(ctx, date, id, force, d.reconciler())
}

// publishWith is Publish through rec, which tests stand fakes in.
func (d Deps) publishWith(ctx context.Context, date, id string, force bool, rc refresh.Reconciler) (refresh.Applied, error) {
	if _, err := d.vault(); err != nil {
		return refresh.Applied{}, err
	}
	date, err := d.dayOf(date)
	if err != nil {
		return refresh.Applied{}, err
	}
	s := d.records()
	unlock, err := s.Engine.LockRefresh(ctx)
	if err != nil {
		return refresh.Applied{}, err
	}
	defer unlock()
	if rc.Run.Store == nil {
		rc.Run.Store = s
	}
	if rc.Run.Date == "" {
		rc.Run.Date = date
	}
	rec, err := s.Get(id)
	if err != nil {
		return refresh.Applied{}, err
	}
	var members []*record.Record
	if rec.Kind == record.KindBatch {
		if members, err = s.List(record.InBatch(rec.ID)); err != nil {
			return refresh.Applied{}, err
		}
	}
	plan, pubErr := rc.PublishOne(ctx, rec, members, force)
	var applied []refresh.Applied
	var skipped []refresh.Skipped
	if _, err := s.Mutate(ctx, date, "publish", func(tx *record.Tx) (string, error) {
		var err error
		applied, skipped, err = plan.Apply(tx, date)
		return headline(applied), err
	}); err != nil {
		return refresh.Applied{}, err
	}
	if pubErr != nil {
		return refresh.Applied{}, pubErr
	}
	if len(skipped) > 0 {
		return refresh.Applied{}, errors.New(skipped[0].Reason)
	}
	if len(applied) == 0 {
		return refresh.Applied{}, errors.New("nothing was published")
	}
	return applied[0], nil
}
