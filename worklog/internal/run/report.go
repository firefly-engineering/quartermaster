package run

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/firefly-engineering/quartermaster/worklog/internal/dispatch"
	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
	"github.com/firefly-engineering/quartermaster/worklog/internal/publish"
	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
)

// A sandboxed worker has no worklog tool: it reports through publish.ReportFile in its checkout,
// which run reads from the working directory and parses through publish.ParseReport as hostile
// input (ADR 0025, spec §9.2).

// Has reports whether rec has a run to look at. Its worker is sandboxed, so it reports through
// its checkout's report file, and rec is in progress, or waiting in a phase whose report is read
// again (vocab.PhaseTraits).
func (d Deps) Has(rec *record.Record) bool {
	return rec.WS != "" && d.Harnesses[rec.Harness].Sandbox != "" &&
		(rec.State == note.InProgress || reportWasRefused(rec) || reportWaiting(rec))
}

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

// sameWaiting reports whether rep still says WAITING with rec's current summary, so applying it
// would change nothing.
func sameWaiting(rec *record.Record, rep publish.Report) bool {
	return rec.State == note.Waiting && rep.State == publish.ReportWaiting && rep.Summary == rec.Summary
}

// readNewReport reads rec's checkout report and suppresses a WAITING report whose summary is
// unchanged from rec's, so a probe and a full look agree on what would be applied.
func (d Deps) readNewReport(ctx context.Context, rec *record.Record) reportRead {
	r := d.readReport(ctx, rec, rec.Report)
	if r.reason == "" && sameWaiting(rec, r.rep) {
		return reportRead{reason: "its waiting summary is unchanged"}
	}
	return r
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

// readReport reads and checks the report in rec's checkout, from its working directory: never from a
// commit. A symlink anywhere on its path is refused, so the worker cannot make run read
// another file.
func (d Deps) readReport(ctx context.Context, rec *record.Record, applied string) reportRead {
	ws := rec.WS
	data, err := readReportFile(ws)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return reportRead{reason: "no report yet"}
	case err != nil:
		return reportRead{reason: "report skipped: " + err.Error(), refused: true}
	}
	rep, err := publish.ParseReport(data, func(name string) error { return d.bookmarkOf(ctx, ws, name) })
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

// readReportFile reads publish.ReportFile under ws, at most publish.MaxReportSize+1 bytes, a
// regular file that no symlink leads to.
func readReportFile(ws string) ([]byte, error) {
	dir := filepath.Join(ws, filepath.Dir(publish.ReportFile))
	path := filepath.Join(ws, publish.ReportFile)
	for _, p := range []string{dir, path} {
		fi, err := os.Lstat(p)
		if err != nil {
			return nil, err
		}
		if fi.Mode()&fs.ModeSymlink != 0 || p == path && !fi.Mode().IsRegular() {
			return nil, errors.New("the report path is a symlink or not a regular file")
		}
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(io.LimitReader(f, publish.MaxReportSize+1))
	if err != nil {
		return nil, fmt.Errorf("reading the report: %w", err)
	}
	return data, nil
}

// errUnchecked is a bookmark that could not be checked.
var errUnchecked = errors.New("it could not be checked")

// bookmarkOf asks whether name is one of the bookmarks of the clone at ws, as a branch head,
// with `git ls-remote --heads <ws>` run in the project's main checkout: git's upload-pack is
// meant for untrusted repositories, and run never runs jj or git with the worker's clone as
// its repo or cwd, since both load the clone's own config (core.fsmonitor, aliases). A jj clone is
// colocated, so its bookmarks are the branches under refs/heads.
func (d Deps) bookmarkOf(ctx context.Context, ws, name string) error {
	if d.Git == nil {
		return fmt.Errorf("%w: git is not available", errUnchecked)
	}
	owner, repo, _ := dispatch.SplitCheckout(ws)
	project := d.Projects.Project(owner + "/" + repo).Path
	if project == "" {
		return fmt.Errorf("%w: the project's checkout is not known", errUnchecked)
	}
	out, err := d.Git(ctx, "-C", project, "ls-remote", "--heads", ws)
	if err != nil {
		return fmt.Errorf("%w: its clone's bookmarks could not be listed", errUnchecked)
	}
	for _, l := range strings.Split(string(out), "\n") {
		if _, ref, ok := strings.Cut(l, "\t"); ok && ref == "refs/heads/"+name {
			return nil
		}
	}
	return errors.New("the clone has no such bookmark")
}

// reportApply is a report's part of an update: its hash, the hash the record had when read, and
// whether it marks the record awaiting publication (IN_REVIEW) rather than moving it (WAITING).
type reportApply struct {
	hash, was string
	awaiting  bool
	// items are the record's recommendations with the report's responses; nil leaves them.
	items []publish.ReviewItem
	// rework is the record's rework after a report of it, nil leaves it.
	rework *publish.Rework
}

// reportUpdate plans applying rep to rec, in progress with a sandboxed harness: WAITING moves it
// with the sanitised summary; IN_REVIEW only marks it awaiting publication (the publisher moves
// it, with its PR) and keeps the report's hash.
func reportUpdate(u Update, rec *record.Record, rep publish.Report) Update {
	u.rep = &reportApply{hash: rep.Hash, was: rec.Report, awaiting: rep.State == publish.ReportInReview}
	u.Report = rep.Hash
	if rep.State == publish.ReportWaiting {
		u.phase, _ = record.AskedPhase(rep.Summary) // ParseReport checked it
		return u.transition(note.Waiting, rep.Summary)
	}
	u.To = u.From
	u.phase = record.PhaseAwaiting
	u.Publish = PublishAwaiting
	u.Summary = rep.Summary
	return u
}
