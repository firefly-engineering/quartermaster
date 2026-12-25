package record

import (
	"strings"

	"github.com/firefly-engineering/quartermaster/internal/claim"
	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
	"github.com/firefly-engineering/quartermaster/worklog/internal/publish"
)

// The starts of the summaries that say why a record waits. The run package writes them and
// decides from the stored phase; this file reads them for a record that stores none.
const (
	QuestionPrefix      = "question:"
	StuckPrefix         = "stuck:"
	StalledPrefix       = claim.StalledPrefix
	ReportRefusedPrefix = StalledPrefix + " report skipped:"
	ExitedPrefix        = "worker exited:"
	RefusedPrefix       = "publish refused:"
)

// KeyOldPublish is the key the phase replaces, never written: a record not written since still
// has it.
const KeyOldPublish = "publish"

// AskedPhase is the phase a WAITING summary asks with, a worker's report's or its own move's:
// false for any other summary.
func AskedPhase(summary string) (Phase, bool) {
	switch {
	case strings.HasPrefix(summary, QuestionPrefix):
		return PhaseQuestion, true
	case strings.HasPrefix(summary, StuckPrefix):
		return PhaseStuck, true
	}
	return "", false
}

// meantPhase sets the phase of r, which stores none, to what its old `publish` key, else its
// WAITING summary, means.
func (r *Record) meantPhase(publishKey string) {
	switch p := Phase(publishKey); p {
	case PhaseAwaiting, PhaseReview:
		r.Phase = p
		return
	case PhaseRefused:
		r.Phase = p
		r.meantRefusal()
		return
	}
	if r.State != note.Waiting {
		return
	}
	if p, ok := AskedPhase(r.Summary); ok {
		r.Phase = p
		return
	}
	switch {
	case strings.HasPrefix(r.Summary, RefusedPrefix):
		r.Phase = PhaseRefused
		r.meantRefusal()
	case strings.HasPrefix(r.Summary, ReportRefusedPrefix):
		r.Phase = PhaseRefusedReport
	case strings.HasPrefix(r.Summary, StalledPrefix):
		r.Phase = PhaseStalled
	case strings.HasPrefix(r.Summary, ExitedPrefix):
		r.Phase = PhaseExited
	}
}

// meantRefusal reads the gate of a refusal, and why its reviewer stopped, out of its summary.
func (r *Record) meantRefusal() {
	rest, ok := strings.CutPrefix(r.Summary, RefusedPrefix+" ")
	if !ok {
		return
	}
	gate, reason, ok := strings.Cut(rest, ": ")
	if !ok {
		return
	}
	r.Gate = gate
	if gate == publish.GateVerdict {
		if why, ok := strings.CutPrefix(reason, publish.ReviewerStoppedReason); ok {
			r.ReviewerStopped = why
		}
	}
}
