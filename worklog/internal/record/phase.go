package record

import (
	"slices"

	"github.com/firefly-engineering/quartermaster/internal/claim"
)

// Phase is how far a worker's run on a record has got (ADR 0028), the record's `phase` key: ""
// on a record with no run. This file is the names and their table, and imports nothing of the
// worklog.
type Phase string

// The phases of a run.
const (
	PhaseWorking       Phase = "working"          // dispatched, its agent at work
	PhaseQuestion      Phase = "question"         // the worker asked something
	PhaseStuck         Phase = "stuck"            // the worker gave up
	PhaseStalled       Phase = claim.PhaseStalled // the worker went idle without moving its record
	PhaseExited        Phase = "exited"           // the worker is gone
	PhaseRefusedReport Phase = "refused-report"   // the worker stopped leaving a report that fails a check
	PhaseAwaiting      Phase = "awaiting"         // its reported changes wait on the publisher
	PhaseReview        Phase = "review"           // they wait on the reviewer's verdict
	PhaseRefused       Phase = "refused"          // the publisher refused them
	PhasePublished     Phase = "published"        // the publisher pushed them
)

// PhaseTraits is what a phase means to those who act on a record.
type PhaseTraits struct {
	Phase Phase
	// ReadsReport says refresh reads the run's report again while the record is WAITING; an
	// IN_PROGRESS record's is read whatever its phase.
	ReadsReport      bool
	WaitsOnDeveloper bool // the developer is who it waits on
	AgentRuns        bool // an agent is running: the worker's, or the reviewer's
}

var phaseTable = []PhaseTraits{
	{Phase: PhaseWorking, AgentRuns: true},
	{Phase: PhaseQuestion, ReadsReport: true, WaitsOnDeveloper: true},
	{Phase: PhaseStuck, ReadsReport: true, WaitsOnDeveloper: true},
	{Phase: PhaseStalled, ReadsReport: true, WaitsOnDeveloper: true},
	{Phase: PhaseExited, ReadsReport: true, WaitsOnDeveloper: true},
	{Phase: PhaseRefusedReport, ReadsReport: true, WaitsOnDeveloper: true},
	{Phase: PhaseAwaiting},
	{Phase: PhaseReview, AgentRuns: true},
	{Phase: PhaseRefused, WaitsOnDeveloper: true},
	{Phase: PhasePublished},
}

// Phases lists every phase, in the table's order.
func Phases() []Phase {
	out := make([]Phase, len(phaseTable))
	for i, t := range phaseTable {
		out[i] = t.Phase
	}
	return out
}

// Valid reports whether p is one of Phases.
func (p Phase) Valid() bool { return slices.Contains(Phases(), p) }

// Traits is p's row of the table, all false for "" and any name the table lacks.
func (p Phase) Traits() PhaseTraits {
	for _, t := range phaseTable {
		if t.Phase == p {
			return t
		}
	}
	return PhaseTraits{}
}
