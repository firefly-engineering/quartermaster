package record

import (
	"slices"
	"strings"
	"time"

	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
)

// AskedPrefixes are the summary prefixes of a record that asks something of the developer.
var AskedPrefixes = []string{QuestionPrefix, StuckPrefix, StalledPrefix}

// SinceLayout is how `waiting_since` is written: the local time, in the one format Bases'
// date() documents.
const SinceLayout = "2006-01-02 15:04:05"

// Asks reports whether r's summary asks something of the developer.
func (r *Record) Asks() bool {
	return slices.ContainsFunc(AskedPrefixes, func(p string) bool { return strings.HasPrefix(r.Summary, p) })
}

// WaitsOnDeveloper reports whether an agent or a publish of r waits on the developer for
// something specific, the Go twin of the dashboard's *Waiting on you* filter: r is open, no
// event, and it is WAITING with a question, its publish was refused, or its pane is blocked.
func (r *Record) WaitsOnDeveloper() bool {
	return r.Open() && r.Kind != KindEvent &&
		(r.State == note.Waiting && r.Asks() || r.Phase == PhaseRefused || r.Blocked)
}

// JumpsToPane reports whether what r waits for is in its pane: a blocked agent, or a refused
// publish whose tab is open. Its ▶ then focuses that pane.
func (r *Record) JumpsToPane() bool {
	return r.Open() && r.Pane != "" && (r.Blocked || r.Phase == PhaseRefused)
}

// settle keeps the keys that follow from the others, on every write: only an open record with a
// pane is blocked, and `waiting_since` says when the record started to wait on the developer (an
// open event too, so a view shows its age), which it loses when it no longer does.
func (r *Record) settle(now func() time.Time) {
	if r.Phase != PhaseRefused {
		r.Gate, r.ReviewerStopped = "", ""
	}
	if !r.Open() || r.Pane == "" {
		r.Blocked = false
	}
	switch {
	case !r.WaitsOnDeveloper() && (r.Kind != KindEvent || !r.Open()):
		r.WaitingSince = ""
	case r.WaitingSince == "":
		if now == nil {
			now = time.Now
		}
		at := now()
		// An event raised on an earlier day, written before this key, is not a new hold.
		if day, err := time.Parse(time.DateOnly, r.Created); r.Kind == KindEvent && err == nil && r.Created < at.Format(time.DateOnly) {
			at = day
		}
		r.WaitingSince = at.Format(SinceLayout)
	}
}
