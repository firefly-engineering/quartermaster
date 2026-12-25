package record

import (
	"strings"

	"github.com/firefly-engineering/quartermaster/internal/vocab"
	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
	"github.com/firefly-engineering/quartermaster/worklog/internal/publish"
)

// The starts of the summaries that say why a record waits. Their writers import them and every
// reader decides from the stored phase; this file reads them for a record that stores none.
const (
	QuestionPrefix      = vocab.QuestionPrefix
	StuckPrefix         = vocab.StuckPrefix
	StalledPrefix       = vocab.StalledPrefix
	ReportRefusedPrefix = StalledPrefix + " report skipped:"
	ExitedPrefix        = "worker exited:"
	RefusedPrefix       = "publish refused:"
	// EscalatedPrefix starts the summary of a stuck record escalated to a higher tier, which waits
	// by hand for its re-dispatch (the worklog skill, "Escalation").
	EscalatedPrefix = "escalated from"
)

// KeyOldPublish is the key the phase replaces, never written: a record not written since still
// has it.
const KeyOldPublish = "publish"

// prefixOf starts the summary a record of phase p was given, "" for a phase with none.
func prefixOf(p Phase) string {
	switch p {
	case PhaseQuestion:
		return QuestionPrefix
	case PhaseStuck:
		return StuckPrefix
	case PhaseStalled, PhaseRefusedReport:
		return StalledPrefix
	case PhaseExited:
		return ExitedPrefix
	case PhaseRefused:
		return RefusedPrefix
	}
	return ""
}

// Reason is r's summary without the words that say its phase: the question asked, what stopped
// the worker or why the publish was refused.
func (r *Record) Reason() string {
	return strings.TrimSpace(strings.TrimPrefix(r.Summary, prefixOf(r.Phase)))
}

// restates reports whether summary, restating a WAITING record, gives it another reason rather
// than rewording the one it has: it asks, escalates it, or answers a triage.
func (r *Record) restates(summary string) bool {
	_, asks := AskedPhase(summary)
	_, answers := vocab.Answer(summary)
	return asks || strings.HasPrefix(summary, EscalatedPrefix) ||
		r.Kind == KindTriage && answers
}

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
