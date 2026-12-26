package publish

import "github.com/firefly-engineering/quartermaster/worklog/internal/runlog"

// What a run keeps on its record, [runlog]'s, which the record reads without this package.
type (
	Class          = runlog.Class
	Recommendation = runlog.Recommendation
	Answer         = runlog.Answer
	ReviewItem     = runlog.ReviewItem
	Rework         = runlog.Rework
	Decision       = runlog.Decision
)

// Their values, [runlog]'s.
const (
	Blocking = runlog.Blocking
	Advice   = runlog.Advice

	AnswerDone     = runlog.AnswerDone
	AnswerDeclined = runlog.AnswerDeclined

	ReworkAdopted = runlog.ReworkAdopted
	ReworkKept    = runlog.ReworkKept
	ReworkRefused = runlog.ReworkRefused

	WorthReworking = runlog.WorthReworking
	NothingNew     = runlog.NothingNew
	DecidedYes     = runlog.DecidedYes
	DecidedNo      = runlog.DecidedNo

	ReviewerStoppedReason = runlog.ReviewerStoppedReason
)
