package vocab

import "slices"

// Stage is which agent's turn a worker's run is at (ADR 0029), the record's `stage` key: "" on
// a record with no run. A run goes through the stages in the order of Stages; a new report of
// the run is reviewed again.
type Stage string

// The stages of a run.
const (
	StageImplement Stage = "implement"
	StageRework    Stage = "rework" // no run enters it yet
	StageReview    Stage = "review"
	StageRespond   Stage = "respond" // no run enters it yet
	StagePublish   Stage = "publish"
)

var stages = []Stage{StageImplement, StageRework, StageReview, StageRespond, StagePublish}

// Stages lists every stage, in the order a run goes through them.
func Stages() []Stage { return slices.Clone(stages) }

// Valid reports whether s is one of Stages.
func (s Stage) Valid() bool { return slices.Contains(stages, s) }
