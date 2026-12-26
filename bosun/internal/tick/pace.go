package tick

import (
	"context"
	"path/filepath"
	"time"

	"github.com/firefly-engineering/quartermaster/bosun/internal/pace"
)

// Due is whether a firing of the timer at now runs a full tick, and with a [pace] table why
// (docs/bosun.md, "Pace"); with none every firing does. It reads local state only: bosun's state
// directory and, through `worklog reports`, the records and the runs' directories. It takes no
// lock.
func (t *Tick) Due(ctx context.Context, now time.Time) (reason string, due bool) {
	if t.cfg.Pace == nil || t.dir == "" { // with no directory, Run says so
		return "", true
	}
	if pace.Pending(filepath.Join(t.dir, pace.WakeFile)) {
		return pace.Wake, true
	}
	st := pace.Load(filepath.Join(t.dir, pace.File))
	for id, hash := range t.reports(ctx) {
		if st.Reports[id] != hash {
			return pace.Report, true
		}
	}
	active, idle, hold := t.cfg.Pace.Durations()
	reason = st.Due(now, active, idle, hold)
	return reason, reason != ""
}

// reports are the hashes of the reports no record has applied, by record id. A worklog that
// cannot say has none: the next tick due by the clock runs its refresh, which reports why.
func (t *Tick) reports(ctx context.Context) map[string]string {
	wl, err := t.worklog()
	if err != nil {
		return nil
	}
	reports, err := wl.Reports(ctx)
	if err != nil {
		return nil
	}
	return reports
}
