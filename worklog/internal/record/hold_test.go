package record

import (
	"testing"
	"time"

	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
)

// Only a run that awaits the publisher is held: what takes it elsewhere ends the hold on the next write.
func TestHoldEndsWithTheWait(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 24, 10, 0, 0, 0, time.Local)
	for name, tt := range map[string]struct {
		edit func(*Record)
		held bool
	}{
		"nothing":                    {func(*Record) {}, true},
		"a review":                   {func(r *Record) { r.Reach(PhaseReview, r.Gate, "") }, true},
		"published":                  {func(r *Record) { r.Reach(PhasePublished, "", "") }, false},
		"refused":                    {func(r *Record) { r.Refuse("sign", "", nil) }, false},
		"at work":                    {func(r *Record) { r.Reach(PhaseWorking, "", "") }, false},
		"moved to IN_REVIEW by hand": {func(r *Record) { _ = r.Move(note.InReview, "pushed it myself", "2026-12-24") }, false},
		"moved to WAITING by hand":   {func(r *Record) { _ = r.Move(note.Waiting, "on a call", "2026-12-24") }, false},
		"dropped":                    {func(r *Record) { _ = r.Move(note.Dropped, "no", "2026-12-24") }, false},
	} {
		r := &Record{State: note.InProgress, Kind: KindIssue}
		r.WS, r.Phase = "/ws/a", PhaseAwaiting
		r.Hold("why", now, time.Hour)
		r.Hold("why", now.Add(2*time.Hour), time.Hour)
		tt.edit(r)
		r.settle(func() time.Time { return now.Add(3 * time.Hour) })
		if held := r.HeldReason != "" && r.HeldSince != "" && r.HoldOverdue; held != tt.held || !held && (r.HeldReason != "" || r.HeldSince != "" || r.HoldOverdue) {
			t.Errorf("%s: held %q since %q, overdue %v", name, r.HeldReason, r.HeldSince, r.HoldOverdue)
		}
	}
}
