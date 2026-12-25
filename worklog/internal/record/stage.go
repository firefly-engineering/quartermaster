package record

import "github.com/firefly-engineering/quartermaster/internal/vocab"

// Stage is which agent's turn a worker's run is at (ADR 0029), the record's `stage` key.
type Stage = vocab.Stage

// The stages of a run, [vocab]'s.
const (
	StageImplement = vocab.StageImplement
	StageRework    = vocab.StageRework
	StageReview    = vocab.StageReview
	StageRespond   = vocab.StageRespond
	StagePublish   = vocab.StagePublish
)
