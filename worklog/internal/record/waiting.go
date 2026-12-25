package record

import (
	"slices"
	"strings"
	"time"

	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
)

// Asks reports whether a record of phase p asks something of the developer: it waits on them,
// for anything but a refused publish, which only *Waiting on you* lists.
func (p Phase) Asks() bool { return p != PhaseRefused && p.Traits().WaitsOnDeveloper }

// AskedPrefixes are the summary starts of the phases that ask, as a record that stores no phase
// has them.
var AskedPrefixes = askedPrefixes()

func askedPrefixes() (out []string) {
	for _, p := range Phases() {
		// A refused report's summary starts as a stalled one's does.
		if p.Asks() && !slices.ContainsFunc(out, func(q string) bool { return strings.HasPrefix(p.prefix(), q) }) {
			out = append(out, p.prefix())
		}
	}
	return out
}

// SinceLayout is how `waiting_since` is written: the local time, in the one format Bases'
// date() documents.
const SinceLayout = "2006-01-02 15:04:05"

// Asks reports whether r asks something of the developer.
func (r *Record) Asks() bool { return r.Phase.Asks() }

// WaitsOnDeveloper reports whether an agent or a publish of r waits on the developer for
// something specific, the Go twin of the dashboard's *Waiting on you* filter: r is open, no
// event, and it is WAITING in a phase that waits on them, its publish was refused, or its pane is
// blocked.
func (r *Record) WaitsOnDeveloper() bool {
	return r.Open() && r.Kind != KindEvent &&
		(r.State == note.Waiting && r.Phase.Traits().WaitsOnDeveloper || r.Phase == PhaseRefused || r.Blocked)
}

// JumpsToPane reports whether what r waits for is in its pane: a blocked agent, or a refused
// publish whose tab is open. Its ▶ then focuses that pane.
func (r *Record) JumpsToPane() bool {
	return r.Open() && r.Pane != "" && (r.Blocked || r.Phase == PhaseRefused)
}

// settle keeps the keys that follow from the others, on every write: a WAITING record with no
// phase takes the one its summary asks with, only an open record with a
// pane is blocked, and `waiting_since` says when the record started to wait on the developer (an
// open event too, so a view shows its age), which it loses when it no longer does.
func (r *Record) settle(now func() time.Time) {
	// A wait written by hand, by a worker or by bosun says its phase in its summary, once.
	if r.Phase == "" {
		r.meantPhase("")
	}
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
