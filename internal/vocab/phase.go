package vocab

import "slices"

// Phase is how far a worker's run on a record has got (ADR 0028), the record's `phase` key: ""
// on a record with no run.
type Phase string

// The phases of a run.
const (
	PhaseWorking       Phase = "working"        // dispatched, its agent at work
	PhaseQuestion      Phase = "question"       // the worker asked something
	PhaseStuck         Phase = "stuck"          // the worker gave up
	PhaseStalled       Phase = "stalled"        // the worker went idle without moving its record
	PhaseExited        Phase = "exited"         // the worker is gone
	PhaseRefusedReport Phase = "refused-report" // the worker stopped leaving a report that fails a check
	PhaseAwaiting      Phase = "awaiting"       // its reported changes wait on the publisher
	PhaseReview        Phase = "review"         // they wait on the reviewer's recommendations
	PhaseRefused       Phase = "refused"        // the publisher refused them
	PhasePublished     Phase = "published"      // the publisher pushed them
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

// Asks reports whether a record of phase p asks something of the developer: it waits on them,
// for anything but a refused publish, which only *Waiting on you* lists.
func (p Phase) Asks() bool { return p != PhaseRefused && p.Traits().WaitsOnDeveloper }

// AgentRunning reports whether a record has a fresh dispatch's agent running: IN_PROGRESS with a
// checkout, and either no phase or a phase whose traits say an agent runs (ADR 0028). Both the
// dashboard's pulse and bosun's caps decide from this.
func AgentRunning(state, ws string, phase Phase) bool {
	return state == InProgress && ws != "" && (phase == "" || phase.Traits().AgentRuns)
}
