package run

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"slices"
	"sync"

	"github.com/firefly-engineering/quartermaster/worklog/internal/dispatch"
	"github.com/firefly-engineering/quartermaster/worklog/internal/environment"
	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
	"github.com/firefly-engineering/quartermaster/worklog/internal/publish"
	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
)

// A sandboxed worker has no worklog tool: it reports through a file (environment.Report),
// which run collects and parses through publish.ParseReport as hostile
// input (ADR 0025, spec §9.2).

func reportWasRefused(rec *record.Record) bool {
	return rec.State == note.Waiting && rec.Phase == record.PhaseRefusedReport
}

// reportWaiting reports whether rec waits in another phase whose report is read again: on what
// its worker's report asked (question, stuck), where rec.Report names the applied report and a
// record with none never reported, or on a worker that stalled or exited.
func reportWaiting(rec *record.Record) bool {
	asked := rec.Phase == record.PhaseQuestion || rec.Phase == record.PhaseStuck
	return rec.State == note.Waiting && rec.Phase != record.PhaseRefusedReport && rec.Phase.Traits().ReadsReport &&
		(!asked || rec.Report != "")
}

// reportRead is what reading a checkout's report file found.
type reportRead struct {
	rep publish.Report
	// reason is why there is nothing to apply: no report yet, one that failed a check, or one
	// applied already. "" with a report.
	reason string
	// refused says the report is there and failed a check.
	refused bool
	// unchecked says a refused report could not be checked, for no fault of its own.
	unchecked bool
}

// unreadable is a report that the environment could not hand over.
func unreadable(err error) reportRead {
	return reportRead{reason: "report skipped: " + err.Error(), refused: true, unchecked: true}
}

// readReport collects and checks the report of rec's run.
func (d Deps) readReport(ctx context.Context, rec *record.Record, applied string) reportRead {
	run := d.collect(dispatch.PlacedOf(rec, rec.WS))
	data, err := run.File(ctx, environment.Report, publish.MaxReportSize)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return reportRead{reason: "no report yet"}
	case errors.Is(err, environment.TooLarge):
		return reportRead{reason: fmt.Sprintf("report skipped: the report is over %d bytes", publish.MaxReportSize), refused: true}
	case errors.As(err, new(environment.FileRefusal)):
		return reportRead{reason: "report skipped: the report path is a symlink or not a regular file", refused: true}
	case err != nil: // the environment's failure, not the worker's
		return unreadable(err)
	}
	// Listed once, for the first bookmark: a listing may be a round trip to the run's environment.
	branches := sync.OnceValues(func() ([]string, error) { return run.Branches(ctx) })
	rep, err := publish.ParseReport(data, func(name string) error { return bookmarkOf(branches, name) })
	if err != nil {
		return reportRead{reason: "report skipped: " + err.Error(), refused: true, unchecked: errors.Is(err, errUnchecked)}
	}
	if rep.Hash == applied {
		return reportRead{reason: "its report was applied already"}
	}
	// Only a rework has a first implementation to keep.
	if rep.KeepFirst != "" && !reworking(rec) {
		return reportRead{reason: "report skipped: only a rework's report may keep the first implementation", refused: true}
	}
	// A report of the respond stage answers every recommendation it was asked.
	if rec.Stage == record.StageRespond && rep.State == publish.ReportInReview {
		if _, err := publish.ApplyResponses(rec.Recommendations, rec.ReviewRound, rep.Responses); err != nil {
			return reportRead{reason: "report skipped: " + err.Error(), refused: true}
		}
	}
	return reportRead{rep: rep}
}

// errUnchecked is a bookmark that could not be checked.
var errUnchecked = errors.New("it could not be checked")

// bookmarkOf asks whether name is one of a run's branches.
func bookmarkOf(branches func() ([]string, error), name string) error {
	have, err := branches()
	if err != nil {
		return fmt.Errorf("%w: %v", errUnchecked, err)
	}
	if !slices.Contains(have, name) {
		return errors.New("the clone has no such bookmark")
	}
	return nil
}
