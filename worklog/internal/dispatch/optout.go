package dispatch

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/firefly-engineering/quartermaster/internal/tracker"
	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
	"github.com/firefly-engineering/quartermaster/worklog/internal/publish"
	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
)

// OptedOut reports whether the issue of rec's run carries label, which keeps it from every
// optional stage (spec §9.2): a batch's, only when every one of members' does. "" is no label. The
// issue is read from trk as it is now; a record with no issue has its own labels.
func OptedOut(ctx context.Context, trk tracker.Tracker, label string, rec *record.Record, members []*record.Record) (bool, error) {
	if label == "" {
		return false, nil
	}
	of := []*record.Record{rec}
	if len(members) > 0 {
		of = members
	}
	for _, r := range of {
		labels, err := labelsOf(ctx, trk, r)
		if err != nil {
			return false, err
		}
		if !slices.ContainsFunc(labels, func(l string) bool { return strings.EqualFold(l, label) }) {
			return false, nil
		}
	}
	return true, nil
}

// labelsOf is the labels of r's issue, read from trk as it is now, or r's own when it has none.
func labelsOf(ctx context.Context, trk tracker.Tracker, r *record.Record) ([]string, error) {
	if r.Ref == (note.Ref{}) {
		return r.Labels, nil
	}
	if trk == nil {
		return nil, errors.New("no tracker")
	}
	is, err := trk.Issue(ctx, r.Ref)
	if err != nil {
		return nil, fmt.Errorf("the labels of %s: %w", r.Ref, err)
	}
	return is.Labels, nil
}

// MayRework reports whether the first report of rec's run may yet be reworked (publish.Run), in a
// project of these stages: its follow-ups then wait. One whose issue cannot be read may.
func MayRework(ctx context.Context, trk tracker.Tracker, stages config.Stages, label string, rec *record.Record) bool {
	run := publish.Run{Progress: rec.Progress(), Stages: stages}
	if !run.WillRework() {
		return false
	}
	var err error
	run.OptedOut, err = OptedOut(ctx, trk, label, rec, nil)
	return err != nil || run.WillRework()
}
