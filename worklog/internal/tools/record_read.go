package tools

import (
	"context"
	"errors"
	"fmt"

	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
)

// RecordReadInput is record_read's input: an id or a ref, one of them.
type RecordReadInput struct {
	ID  string `json:"id,omitempty" jsonschema:"the record's id"`
	Ref string `json:"ref,omitempty" jsonschema:"the issue it is about, owner/repo#N, <workspace>/<TEAM>-<N> or beadwork:owner/repo/<task>; the record the id rule derives from it"`
}

// RecordReadOutput is record_read's result.
type RecordReadOutput struct {
	Record *RecordView `json:"record" jsonschema:"the record, in whatever state, DONE and DROPPED included; null when none exists"`
}

// recordRead reads one record by id or ref, in any state: day_read lists the open ones only, so
// this is how a caller sees a closed record (bosun's claim check and its events). It never
// writes, and needs no journal.
func (d Deps) recordRead(_ context.Context, in RecordReadInput) (RecordReadOutput, error) {
	if (in.ID == "") == (in.Ref == "") {
		return RecordReadOutput{}, errors.New("record_read needs an id or a ref, one of them")
	}
	s := d.records()
	var r *record.Record
	var err error
	if in.ID != "" {
		r, err = s.Get(in.ID)
	} else {
		ref, perr := note.ParseRef(in.Ref, "")
		if perr != nil {
			return RecordReadOutput{}, perr
		}
		r, err = s.ByRef(ref)
	}
	if errors.Is(err, record.ErrNotFound) {
		return RecordReadOutput{}, nil
	}
	if err != nil {
		return RecordReadOutput{}, err
	}
	v, err := recordView(r)
	if err != nil {
		return RecordReadOutput{}, fmt.Errorf("record_read: %w", err)
	}
	return RecordReadOutput{Record: &v}, nil
}
