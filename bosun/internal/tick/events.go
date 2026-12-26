package tick

import (
	"context"

	"github.com/firefly-engineering/quartermaster/bosun/internal/events"
	"github.com/firefly-engineering/quartermaster/bosun/internal/worklog"
)

// flushEvents writes the events the passes reported into today's note, through the worklog. With
// no worklog to call, they go to the output alone.
func (t *Tick) flushEvents(ctx context.Context, rec *events.Recorder) error {
	if rec.Empty() {
		return nil // no pass ran: no worklog to look up
	}
	wl, err := t.worklog()
	if err != nil {
		return rec.Flush(ctx, noNotes{err})
	}
	return rec.Flush(ctx, wl)
}

// noNotes is the notes of a tick that has no worklog: every call fails with why.
type noNotes struct{ why error }

func (n noNotes) Day(context.Context) (worklog.Day, error) { return worklog.Day{}, n.why }
func (n noNotes) UpsertItem(context.Context, worklog.NewItem) (worklog.Item, error) {
	return worklog.Item{}, n.why
}
func (n noNotes) Record(context.Context, worklog.RecordBy) (worklog.Item, bool, error) {
	return worklog.Item{}, false, n.why
}
func (n noNotes) OpenWorkspace(context.Context, string) (bool, error) {
	return false, n.why
}
func (n noNotes) Transition(context.Context, string, string, string) (worklog.Item, error) {
	return worklog.Item{}, n.why
}
