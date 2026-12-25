package run

import (
	"context"

	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
)

// Hold is the lock that serialises a run's intake and publish across callers (spec §7). It is
// taken at the first record with a run to look at, and held until [Hold.Close]: the caller closes
// it once it has written what the looks proved, so the next caller reads that. A caller that meets
// no run takes no lock. The zero value holds nothing; one goroutine uses it.
type Hold struct {
	release func()
	err     error
	// retried are the follow-ups RetryFollowups filed under this hold, by record id: not written
	// yet, so a later read of the record lacks them.
	retried map[string][]record.Followup
}

// take takes the lock of s's vault, unless it is taken. A nil s, a caller that writes no record,
// takes none.
func (h *Hold) take(ctx context.Context, s *record.Store) error {
	if h.release != nil || h.err != nil || s == nil {
		return h.err
	}
	h.release, h.err = s.Engine.LockRun(ctx)
	return h.err
}

// enter takes the lock and returns rec as it is under it: another caller may have taken its run
// in since rec was read.
func (h *Hold) enter(ctx context.Context, s *record.Store, rec *record.Record) (*record.Record, error) {
	if err := h.take(ctx, s); err != nil || s == nil {
		return rec, err
	}
	now, err := s.Get(rec.ID)
	if err != nil {
		return nil, err
	}
	if f := h.retried[rec.ID]; f != nil {
		now.Followups = mergeFollowups(now.Followups, f)
	}
	return now, nil
}

// Err is why the lock could not be taken; nil when it was, or was not asked for.
func (h *Hold) Err() error {
	if h == nil {
		return nil
	}
	return h.err
}

// Close releases the lock, when taken. It is safe on a nil Hold, and to call twice.
func (h *Hold) Close() {
	if h != nil && h.release != nil {
		h.release()
		h.release = nil
	}
}
