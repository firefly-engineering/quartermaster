package tools

import (
	"context"
	"errors"
)

// ErrCarryOverRemoved is carryover_verdict's only result: the tool is gone.
var ErrCarryOverRemoved = errors.New("carryover_verdict is removed: the day's note is a journal with no carry-over " +
	"(ADR 0021, docs/adr/0021-work-items-are-records-and-the-day-is-a-journal.md). A work item is a record that stays open " +
	"until it closes: item_transition moves it, item_upsert files one, and `worklog migrate` turned the old note's open " +
	"items into records. Drop what is no longer relevant with item_transition to DROPPED")

// CarryOverVerdictInput is whatever the caller sends: every input gets the same answer.
type CarryOverVerdictInput map[string]any

// CarryOverVerdictOutput is carryover_verdict's result, which is never returned.
type CarryOverVerdictOutput struct{}

// carryOverVerdict is the deprecated carryover_verdict (ADR 0021): it refuses with the reason.
func (d Deps) carryOverVerdict(context.Context, CarryOverVerdictInput) (CarryOverVerdictOutput, error) {
	return CarryOverVerdictOutput{}, ErrCarryOverRemoved
}
