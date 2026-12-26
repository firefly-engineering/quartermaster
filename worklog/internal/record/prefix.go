package record

import (
	"strings"

	"github.com/firefly-engineering/quartermaster/internal/vocab"
	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
)

// The starts of the summaries that say why a record waits. Their writers import them and every
// reader decides from the stored phase, which AgentRun.waits takes from them once.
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

// The starts of the summaries that used to record facts outside a run: a triage record refresh
// closed because its issue left triage, and a send record whose reply refresh read. Their
// writers import them for people; this file reads them back only for records written before
// `left_triage` and `acked` were keys (spec §4.5).
const (
	LeftTriagePrefix = "left triage: "
	AckedPrefix      = "acked: "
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

// meantFlags sets LeftTriage and Acked on a record written before those keys existed (the key
// is absent from its frontmatter), from the summary prefixes refresh used to read back.
func (r *Record) meantFlags(hasLeftTriage, hasAcked bool) {
	if !hasLeftTriage && r.oldLeftTriage() {
		r.LeftTriage = true
	}
	if !hasAcked && r.oldAcked() {
		r.Acked = true
	}
}

func (r *Record) oldLeftTriage() bool {
	return r.Kind == KindTriage && r.State == note.Done && strings.HasPrefix(r.Summary, LeftTriagePrefix)
}

func (r *Record) oldAcked() bool {
	return r.Kind == KindSend && strings.HasPrefix(r.Summary, AckedPrefix)
}
