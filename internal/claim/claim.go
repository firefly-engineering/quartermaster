// Package claim holds the texts that cross the worklog's CLI between its records and bosun: the
// starts of a `WAITING` summary bosun writes or a prompt names, the phase bosun looks for in a
// record view ([PhaseStalled]), and the reason a dispatch is refused. The worklog's record package wraps it in an error, and bosun,
// which cannot import the worklog's internals, finds it in the CLI's error text, to tell a
// dispatch of a record that someone else claimed from a failure (ADR 0021).
package claim

import (
	"strings"

	"github.com/firefly-engineering/quartermaster/internal/tracker"
)

// Refused is what a refused dispatch says: its record is IN_PROGRESS, DONE or DROPPED.
const Refused = "it is claimed or finished already"

// The starts of the WAITING summaries that say why a record waits.
const (
	QuestionPrefix = "question:" // it asks the developer something
	StuckPrefix    = "stuck:"    // its worker gave up
	StalledPrefix  = "stalled:"  // its agent stopped without moving it
)

// PhaseStalled is the record view's `phase` of a record whose agent stopped without moving it.
const PhaseStalled = "stalled"

// Answer is the text of a summary by which the developer answers a triage's question on its
// record, without [tracker.TriageAnswerPrefix]; false for any other summary.
func Answer(summary string) (string, bool) {
	rest, ok := strings.CutPrefix(summary, tracker.TriageAnswerPrefix)
	return strings.TrimSpace(rest), ok
}
