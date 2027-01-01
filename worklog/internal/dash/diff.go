package dash

import (
	"context"
	"sync"

	tea "charm.land/bubbletea/v2"

	"github.com/firefly-engineering/quartermaster/worklog/internal/runlog"
)

// diff is what a refused run changed in the files it was refused for, read beside the dashboard while
// its record's detail is open.
type diff struct {
	of    *runlog.Refusal // the refusal it is of
	read  bool            // it has been read: lines and err are what came of it
	lines []string
	err   error
}

// diffs are the diffs being read, which end with the dashboard.
type diffs struct {
	ctx  context.Context
	stop context.CancelFunc
	wait sync.WaitGroup
}

// diffMsg is a diff read.
type diffMsg struct {
	want *diff // the placeholder o.diff was set to when this read began
	diff *diff
}

// readDiff has the diff of the opened record read, when it has one not read or being read yet.
func (m *program) readDiff() tea.Cmd {
	o := m.opened
	if o == nil || m.o.Diff == nil {
		return nil
	}
	f := o.record.Refusal
	if f == nil || len(f.Paths) == 0 {
		o.diff = nil
		return nil
	}
	if o.diff != nil && o.diff.of.Equal(f) {
		return nil
	}
	d, rec, diffFn := &diff{of: f}, o.record, m.o.Diff
	o.diff = d
	done := make(chan diffMsg, 1)
	m.diffs.wait.Go(func() {
		read := diff{of: f, read: true}
		read.lines, read.err = diffFn(m.diffs.ctx, rec)
		done <- diffMsg{want: d, diff: &read}
	})
	return func() tea.Msg { return <-done }
}

// tookDiff shows msg's diff in the detail it was read for, if that read is still the current one.
func (m *program) tookDiff(msg diffMsg) {
	if o := m.opened; o != nil && o.diff == msg.want {
		o.diff = msg.diff
		m.drawOpened()
	}
}

// stopDiffs ends the reads under way, and waits until each has removed what it made.
func (m *program) stopDiffs() {
	m.diffs.stop()
	m.diffs.wait.Wait()
}
