package record

import "github.com/firefly-engineering/quartermaster/internal/vocab"

// Phase is how far a worker's run on a record has got (ADR 0028), the record's `phase` key.
type (
	Phase       = vocab.Phase
	PhaseTraits = vocab.PhaseTraits
)

// The phases of a run, [vocab]'s.
const (
	PhaseWorking       = vocab.PhaseWorking
	PhaseQuestion      = vocab.PhaseQuestion
	PhaseStuck         = vocab.PhaseStuck
	PhaseStalled       = vocab.PhaseStalled
	PhaseExited        = vocab.PhaseExited
	PhaseRefusedReport = vocab.PhaseRefusedReport
	PhaseAwaiting      = vocab.PhaseAwaiting
	PhaseReview        = vocab.PhaseReview
	PhaseRefused       = vocab.PhaseRefused
	PhasePublished     = vocab.PhasePublished
)
