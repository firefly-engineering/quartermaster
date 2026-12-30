package run

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/firefly-engineering/quartermaster/internal/rex"
	"github.com/firefly-engineering/quartermaster/internal/rex/rextest"
	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/dispatch"
	"github.com/firefly-engineering/quartermaster/worklog/internal/environment"
	"github.com/firefly-engineering/quartermaster/worklog/internal/hosttools"
	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
	"github.com/firefly-engineering/quartermaster/worklog/internal/publish"
	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
	"github.com/firefly-engineering/quartermaster/worklog/internal/sandbox"
)

// sandboxedWS is a checkout whose report file holds report ("" writes none).
func sandboxedWS(t *testing.T, report string) string {
	t.Helper()
	ws := filepath.Join(t.TempDir(), "o", "r", "issue-1")
	if err := os.MkdirAll(ws, 0o755); err != nil {
		t.Fatal(err)
	}
	if report != "" {
		if err := os.MkdirAll(filepath.Join(ws, publish.ReportDir), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(ws, publish.ReportFile), []byte(report), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return ws
}

// bookmarks is a fake git of a clone with the bookmarks given: it answers `ls-remote --heads <ws>`
// run in the project's checkout, never in the clone.
func bookmarks(t *testing.T, have ...string) Runner {
	return func(_ context.Context, args ...string) ([]byte, error) {
		if len(args) != 5 || args[0] != "-C" || args[1] != "/src/o/r" || args[2] != "ls-remote" || args[3] != "--heads" {
			t.Errorf("git %v: want -C <project> ls-remote --heads <ws>", args)
		}
		var out strings.Builder
		for _, h := range have {
			out.WriteString("0123456789abcdef0123456789abcdef01234567\trefs/heads/" + h + "\n")
		}
		return []byte(out.String()), nil
	}
}

// boxedBy says a record's run is sandboxed by its harness's sandbox key alone (dispatch.Boxed).
func boxedBy(harnesses map[string]config.Harness) func(*record.Record) bool {
	cfg := config.Config{Harness: harnesses}
	return func(r *record.Record) bool { return dispatch.Boxed(cfg, r) }
}

func sandboxedDeps(t *testing.T, git Runner) Deps {
	d := Deps{Rex: rextest.New(t).Client(), Projects: config.Projects{Root: "/src"},
		Settings: Settings{Programs: programs(Programs{Git: git}), Published: boxedBy(map[string]config.Harness{
			"box":   {Kind: "claude", Sandbox: config.SandboxPlaypen},
			"plain": {Kind: "claude"},
		})}}
	d.Environment = playpens(d, t.TempDir())
	return d
}

const waitingReport = `{"state":"WAITING","summary":"question: [which](https://x.example) db?"}`
const reviewReport = `{"state":"IN_REVIEW","summary":"done, see <https://x.example>","changes":[{"bookmark":"feat","title":"T","body":"B"}]}`

func TestRefreshAppliesWaitingReportOnce(t *testing.T) {
	t.Parallel()
	ws := sandboxedWS(t, waitingReport)
	v := newVault(t)
	v.add("w", "state: IN_PROGRESS\nkind: issue\ntitle: t\nharness: box\nws: "+ws+"\n")
	rec := sandboxedDeps(t, bookmarks(t))

	applied, skipped := v.run(rec)
	want := []Applied{{Item: "w", From: "IN_PROGRESS", To: "WAITING", Summary: "question: which db?"}}
	if len(applied) != 1 || applied[0].Item != "w" || applied[0].From != want[0].From || applied[0].To != want[0].To ||
		applied[0].Summary != want[0].Summary || applied[0].Report == "" {
		t.Errorf("applied %+v, want %+v", applied, want)
	}
	if len(skipped) != 0 {
		t.Errorf("skipped %+v", skipped)
	}
	r := v.get("w")
	if r.State != note.Waiting || r.Summary != "question: which db?" || r.Report != applied[0].Report {
		t.Errorf("record %+v", r)
	}

	// Moved back to IN_PROGRESS within the same run with the same file there: not applied twice.
	r.State, r.Summary = note.InProgress, "back at it"
	if _, err := v.store.Mutate(t.Context(), date, "t", func(tx *record.Tx) (string, error) { return "t", tx.Update(r) }); err != nil {
		t.Fatal(err)
	}
	before := v.all()
	applied, skipped = v.run(rec)
	if len(applied) != 0 || v.all() != before {
		t.Errorf("applied %+v, vault changed:\n%s", applied, v.all())
	}
	if len(skipped) != 1 || !strings.Contains(skipped[0].Reason, "applied already") {
		t.Errorf("skipped %+v", skipped)
	}
}

func TestRefreshMarksInReviewReportAwaitingPublication(t *testing.T) {
	t.Parallel()
	ws := sandboxedWS(t, reviewReport)
	v := newVault(t)
	v.add("w", "state: IN_PROGRESS\nkind: issue\ntitle: t\nharness: box\nws: "+ws+"\n")
	applied, _ := v.run(sandboxedDeps(t, bookmarks(t, "feat")))
	if len(applied) != 1 || applied[0].To != "IN_PROGRESS" || applied[0].Publish != PublishAwaiting {
		t.Fatalf("applied %+v", applied)
	}
	r := v.get("w")
	if r.State != note.InProgress || r.Phase != record.PhaseAwaiting || r.Report == "" || r.Summary != "done, see" {
		t.Errorf("record %+v", r)
	}
	// Applying it again in the same run changes nothing.
	before := v.all()
	if applied, skipped := v.run(sandboxedDeps(t, bookmarks(t, "feat"))); len(applied) != 0 || v.all() != before ||
		len(skipped) != 1 || !strings.Contains(skipped[0].Reason, "applied already") {
		t.Errorf("second refresh in same run: applied %+v, skipped %+v", applied, skipped)
	}
	// Claimed for a new run, the exact same report bytes are applied once more, and not twice.
	if _, err := v.store.Mutate(t.Context(), date, "t", func(tx *record.Tx) (string, error) {
		r, err := tx.Get("w")
		if err != nil {
			return "", err
		}
		if err := r.Move(note.InReview, "in review: r#1", date); err != nil {
			return "", err
		}
		if err := r.Claim("again", date); err != nil {
			return "", err
		}
		return "t", tx.Update(r)
	}); err != nil {
		t.Fatal(err)
	}
	firstHash := r.Report
	if applied, skipped := v.run(sandboxedDeps(t, bookmarks(t, "feat"))); len(applied) != 1 ||
		applied[0].Publish != PublishAwaiting || applied[0].Report != firstHash {
		t.Fatalf("after claim: applied %+v, skipped %+v", applied, skipped)
	}
	before = v.all()
	if applied, skipped := v.run(sandboxedDeps(t, bookmarks(t, "feat"))); len(applied) != 0 || v.all() != before ||
		len(skipped) != 1 || !strings.Contains(skipped[0].Reason, "applied already") {
		t.Errorf("second refresh after claim: applied %+v, skipped %+v", applied, skipped)
	}
}

func TestRefreshSkipsABadReport(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ name, report, why string }{
		{"unknown field", `{"state":"WAITING","summary":"stuck: x","pwn":1}`, "unknown field"},
		{"bad state", `{"state":"DONE","summary":"x"}`, "want IN_REVIEW or WAITING"},
		{"no such bookmark", reviewReport, "the clone has no such bookmark"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			ws := sandboxedWS(t, c.report)
			v := newVault(t)
			v.add("w", "state: IN_PROGRESS\nkind: issue\ntitle: t\nharness: box\nws: "+ws+"\n")
			before := v.all()
			applied, skipped := v.run(sandboxedDeps(t, bookmarks(t)))
			if len(applied) != 0 || v.all() != before {
				t.Errorf("applied %+v; record changed", applied)
			}
			if len(skipped) != 1 || !strings.Contains(skipped[0].Reason, "report skipped") || !strings.Contains(skipped[0].Reason, c.why) {
				t.Errorf("skipped %+v, want a reason with %q", skipped, c.why)
			}
		})
	}
}

func TestRefreshWithoutAReportLeavesTheRecord(t *testing.T) {
	t.Parallel()
	v := newVault(t)
	v.add("w", "state: IN_PROGRESS\nkind: issue\ntitle: t\nharness: box\nws: "+sandboxedWS(t, "")+"\n")
	// An unsandboxed harness's report file is not read at all, whatever it says.
	v.add("p", "state: IN_PROGRESS\nkind: issue\ntitle: t\nharness: plain\nws: "+sandboxedWS(t, waitingReport)+"\n")
	before := v.all()
	applied, skipped := v.run(sandboxedDeps(t, bookmarks(t)))
	if len(applied) != 0 || v.all() != before {
		t.Errorf("applied %+v", applied)
	}
	if len(skipped) != 1 || skipped[0].Item != "w" || !strings.Contains(skipped[0].Reason, "no report yet") {
		t.Errorf("skipped %+v", skipped)
	}
}

// A worker that reported its changes ready and stopped is not stalled: its idle agent leaves the
// record awaiting publication as it is.
func TestAwaitingPublicationIsNotStalled(t *testing.T) {
	t.Parallel()
	const ws = "/ws/o/r/issue-1"
	rx := rextest.New(t)
	rx.Edit(func(s *rextest.State) {
		s.Agent(rex.Agent{Kind: "claude", Name: "r-1", Workspace: "w1", Tab: "w1/t1", Pane: "w1/p1", Status: rex.Idle})
	})
	v := newVault(t)
	v.add("i1", "state: IN_PROGRESS\nkind: issue\nharness: box\npane: w1/p1\nws: "+ws+"\nreport: abc\npublish: awaiting\n")
	v.add("i2", "state: IN_PROGRESS\nkind: issue\nharness: box\npane: w1/p1\nws: "+ws+"\n")
	rec := sandboxedDeps(t, bookmarks(t))
	rec.Rex = rx.Client()
	applied, _ := v.run(rec)
	if len(applied) != 1 || applied[0].Item != "i2" || applied[0].To != "WAITING" {
		t.Errorf("applied %+v, want only i2 stalled", applied)
	}
	if r := v.get("i2"); r.Phase != record.PhaseStalled {
		t.Errorf("i2 %+v", r)
	}
}

// A later WAITING report ends the wait on the publisher.
func TestWaitingReportClearsPublish(t *testing.T) {
	t.Parallel()
	v := newVault(t)
	v.add("w", "state: IN_PROGRESS\nkind: issue\nharness: box\nws: "+sandboxedWS(t, waitingReport)+"\nreport: old\npublish: awaiting\n")
	if applied, _ := v.run(sandboxedDeps(t, bookmarks(t))); len(applied) != 1 {
		t.Fatalf("applied %+v", applied)
	}
	if r := v.get("w"); r.State != note.Waiting || r.Phase != record.PhaseQuestion {
		t.Errorf("record %+v", r)
	}
}

// Claiming a record again drops the mark of its earlier run.
func TestClaimClearsPublish(t *testing.T) {
	t.Parallel()
	r := &record.Record{ID: "x", State: note.Waiting, AgentRun: record.AgentRun{Phase: record.PhaseAwaiting}}
	if err := r.Claim("again", date); err != nil || r.Phase != "" {
		t.Errorf("%+v, %v", r, err)
	}
}

// TestReports: what bosun's probe is told is what refresh would apply.
func TestReports(t *testing.T) {
	t.Parallel()
	ws := sandboxedWS(t, reviewReport)
	v := newVault(t)
	v.add("w", "state: IN_PROGRESS\nkind: issue\ntitle: t\nharness: box\nws: "+ws+"\n")
	v.add("p", "state: IN_PROGRESS\nkind: issue\ntitle: t\nharness: plain\nws: "+sandboxedWS(t, waitingReport)+"\n")
	v.add("bad", "state: IN_PROGRESS\nkind: issue\ntitle: t\nharness: box\nws: "+sandboxedWS(t, `{"state":"DONE"}`)+"\n")
	rec := sandboxedDeps(t, bookmarks(t, "feat"))
	news := func() map[string]string {
		return v.reports(rec, "w", "p", "bad")
	}
	got := news()
	if len(got) != 1 || got["w"] == "" {
		t.Fatalf("Reports = %v, want w alone", got)
	}
	v.run(rec)
	if after := news(); len(after) != 0 {
		t.Errorf("Reports once applied = %v", after)
	}
}

// A worker that idles on a report naming a bookmark it never made waits with that reason, and
// the report is read until it passes.
func TestRefusedReportWaitsWithWhyAndAppliesOncePassing(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name, refused, fixed, why string
		state                     note.State
		phase                     record.Phase
		summary                   string
	}{
		{"missing bookmark", reviewReport, reviewReport, `bookmark "feat": the clone has no such bookmark`,
			note.InProgress, record.PhaseAwaiting, "done, see"},
		{"report with no summary", reviewReport, `{"state":"IN_REVIEW","changes":[{"bookmark":"feat","title":"T"}]}`,
			"no such bookmark", note.InProgress, record.PhaseAwaiting, "its report passes now"},
		{"rewritten to a question", `{"state":"WAITING","summary":"which db?"}`, waitingReport, "must start with question:",
			note.Waiting, record.PhaseQuestion, "question: which db?"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			ws := sandboxedWS(t, c.refused)
			rx := rextest.New(t)
			rx.Edit(func(s *rextest.State) {
				s.Agent(rex.Agent{Kind: "claude", Name: "r-1", Workspace: "w1", Tab: "w1/t1", Pane: "w1/p1", Status: rex.Idle})
			})
			v := newVault(t)
			v.add("w", "state: IN_PROGRESS\nkind: issue\ntitle: t\nharness: box\npane: w1/p1\nws: "+ws+"\n")
			rec := sandboxedDeps(t, bookmarks(t))
			rec.Rex = rx.Client()

			v.run(rec)
			r := v.get("w")
			if r.State != note.Waiting || !strings.HasPrefix(r.Summary, ReportRefusedPrefix) ||
				!strings.Contains(r.Summary, c.why) || !r.Asks() || r.Phase != record.PhaseRefusedReport {
				t.Fatalf("record %+v", r)
			}
			// Still refused for the same reason: nothing to write.
			before := v.all()
			if applied, _ := v.run(rec); len(applied) != 0 || v.all() != before {
				t.Errorf("applied %+v", applied)
			}

			if err := os.WriteFile(filepath.Join(ws, publish.ReportFile), []byte(c.fixed), 0o644); err != nil {
				t.Fatal(err)
			}
			setGit(&rec, bookmarks(t, "feat"))
			rec.Environment = playpens(rec, t.TempDir())
			if got := v.reports(rec, "w"); got["w"] == "" {
				t.Errorf("Reports = %v, want w", got)
			}
			applied, skipped := v.run(rec)
			if len(applied) != 1 || applied[0].From != "WAITING" || applied[0].To != c.state.String() {
				t.Fatalf("applied %+v, skipped %+v", applied, skipped)
			}
			if r = v.get("w"); r.State != c.state || r.Phase != c.phase || r.Summary != c.summary || r.Report == "" {
				t.Errorf("record %+v", r)
			}
		})
	}
}

// A refused record whose report now fails another check says the new reason.
func TestRefusedReportReasonFollowsTheFile(t *testing.T) {
	t.Parallel()
	ws := sandboxedWS(t, reviewReport)
	v := newVault(t)
	v.add("w", "state: WAITING\nkind: issue\ntitle: t\nharness: box\npane: w1/p1\nws: "+ws+"\nphase: refused-report\ngate: \"report skipped: old\"\nsummary: \"stalled: report skipped: old; worker idle in pane w1/p1\"\n")
	v.run(sandboxedDeps(t, bookmarks(t)))
	if r := v.get("w"); r.State != note.Waiting || !strings.Contains(r.Summary, `bookmark "feat"`) {
		t.Errorf("record %+v", r)
	}
}

// A record WAITING on its worker's question: or stuck: report has its report read again: an
// unchanged file writes nothing, a new question or reason rewrites the summary, and
// an IN_REVIEW report resumes and marks it awaiting publication.
func TestWaitingReportIsReadAgain(t *testing.T) {
	t.Parallel()
	for _, initial := range []struct{ name, report, summary string }{
		{"question", waitingReport, "question: which db?"},
		{"stuck", `{"state":"WAITING","summary":"stuck: missing fixture"}`, "stuck: missing fixture"},
	} {
		t.Run(initial.name, func(t *testing.T) {
			t.Parallel()
			ws := sandboxedWS(t, initial.report)
			v := newVault(t)
			v.add("w", "state: IN_PROGRESS\nkind: issue\ntitle: t\nharness: box\npane: w1/p1\nws: "+ws+"\n")
			rec := sandboxedDeps(t, bookmarks(t, "feat"))

			// First refresh applies the worker's WAITING report.
			applied, skipped := v.run(rec)
			if len(applied) != 1 || applied[0].To != "WAITING" || len(skipped) != 0 {
				t.Fatalf("initial: applied %+v, skipped %+v", applied, skipped)
			}
			firstHash := v.get("w").Report
			if firstHash == "" {
				t.Fatal("expected report hash on record")
			}

			// Unchanged WAITING report: Reports is empty and refresh commits nothing.
			if got := v.reports(rec, "w"); len(got) != 0 {
				t.Errorf("Reports on unchanged file = %v, want empty", got)
			}
			before := v.all()
			if applied, _ := v.run(rec); len(applied) != 0 || v.all() != before {
				t.Errorf("unchanged: applied %+v, vault changed", applied)
			}

			// Rewritten file with a different WAITING summary: rewrites summary and hash.
			nextWaiting := `{"state":"WAITING","summary":"question: postgres or sqlite?"}`
			if err := os.WriteFile(filepath.Join(ws, publish.ReportFile), []byte(nextWaiting), 0o644); err != nil {
				t.Fatal(err)
			}
			if got := v.reports(rec, "w"); got["w"] == "" {
				t.Errorf("Reports on new question = %v, want w", got)
			}
			applied, skipped = v.run(rec)
			if len(applied) != 1 || applied[0].From != "WAITING" || applied[0].To != "WAITING" ||
				applied[0].Summary != "question: postgres or sqlite?" {
				t.Fatalf("new waiting: applied %+v, skipped %+v", applied, skipped)
			}
			r := v.get("w")
			if r.State != note.Waiting || r.Summary != "question: postgres or sqlite?" || r.Report == firstHash || r.Report == "" {
				t.Errorf("record after new waiting = %+v", r)
			}

			// Answered in pane, worker writes IN_REVIEW: resumes to IN_PROGRESS awaiting publication.
			if err := os.WriteFile(filepath.Join(ws, publish.ReportFile), []byte(reviewReport), 0o644); err != nil {
				t.Fatal(err)
			}
			if got := v.reports(rec, "w"); got["w"] == "" {
				t.Errorf("Reports on IN_REVIEW = %v, want w", got)
			}
			applied, skipped = v.run(rec)
			if len(applied) != 1 || applied[0].From != "WAITING" || applied[0].To != "IN_PROGRESS" ||
				applied[0].Publish != PublishAwaiting {
				t.Fatalf("in review: applied %+v, skipped %+v", applied, skipped)
			}
			r = v.get("w")
			if r.State != note.InProgress || r.Phase != record.PhaseAwaiting || r.Summary != "done, see" || r.Report == "" {
				t.Errorf("record after IN_REVIEW = %+v", r)
			}
		})
	}
}

// A WAITING record whose summary did not come from a worker's report (set by hand,
// escalated from, publish refused) or whose checkout is gone is not read.
func TestWaitingRecordNotFromReportIsNotRead(t *testing.T) {
	t.Parallel()
	ws := sandboxedWS(t, reviewReport)
	cases := []struct{ name, fm string }{
		{"summary set by hand", "state: WAITING\nkind: issue\ntitle: t\nharness: box\nws: " + ws + "\nreport: oldhash\nsummary: \"waiting on design\"\n"},
		{"question set by hand without report", "state: WAITING\nkind: issue\ntitle: t\nharness: box\nws: " + ws + "\nphase: question\nsummary: \"question: set by hand\"\n"},
		{"escalated from", "state: WAITING\nkind: issue\ntitle: t\nharness: box\nws: " + ws + "\nreport: oldhash\nsummary: \"escalated from basic-implementation; stuck: hard\"\n"},
		{"publish refused", "state: WAITING\nkind: issue\ntitle: t\nharness: box\nws: " + ws + "\nreport: oldhash\npublish: refused\nsummary: \"publish refused: size: too big\"\n"},
		{"checkout gone", "state: WAITING\nkind: issue\ntitle: t\nharness: box\nreport: oldhash\nphase: question\nsummary: \"question: which db?\"\n"},
		{"checkout missing on disk", "state: WAITING\nkind: issue\ntitle: t\nharness: box\nws: " + filepath.Join(t.TempDir(), "o", "r", "missing") + "\nreport: oldhash\nphase: question\nsummary: \"question: which db?\"\n"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			v := newVault(t)
			v.add("w", c.fm)
			rec := sandboxedDeps(t, bookmarks(t, "feat"))
			if got := v.reports(rec, "w"); len(got) != 0 {
				t.Errorf("Reports = %v, want empty", got)
			}
			before := v.all()
			if applied, _ := v.run(rec); len(applied) != 0 || v.all() != before {
				t.Errorf("applied %+v, vault changed:\n%s", applied, v.all())
			}
		})
	}
}

// An answered WAITING worker that writes a bad report and goes idle surfaces the refusal reason,
// and keeps having its report read once fixed.
func TestWaitingReportRefusedWhenWorkerIdles(t *testing.T) {
	t.Parallel()
	ws := sandboxedWS(t, waitingReport)
	rx := rextest.New(t)
	rx.Edit(func(s *rextest.State) {
		s.Agent(rex.Agent{Kind: "claude", Name: "r-1", Workspace: "w1", Tab: "w1/t1", Pane: "w1/p1", Status: rex.Idle})
	})
	v := newVault(t)
	v.add("w", "state: IN_PROGRESS\nkind: issue\ntitle: t\nharness: box\npane: w1/p1\nws: "+ws+"\n")
	rec := sandboxedDeps(t, bookmarks(t))
	rec.Rex = rx.Client()

	if applied, _ := v.run(rec); len(applied) != 1 || applied[0].To != "WAITING" {
		t.Fatalf("initial waiting: applied %+v", applied)
	}
	// Worker writes an IN_REVIEW report whose bookmark does not exist and is idle.
	if err := os.WriteFile(filepath.Join(ws, publish.ReportFile), []byte(reviewReport), 0o644); err != nil {
		t.Fatal(err)
	}
	applied, skipped := v.run(rec)
	if len(applied) != 1 || applied[0].From != "WAITING" || applied[0].To != "WAITING" || len(skipped) != 0 {
		t.Fatalf("refused: applied %+v, skipped %+v", applied, skipped)
	}
	if r := v.get("w"); r.State != note.Waiting || !strings.HasPrefix(r.Summary, ReportRefusedPrefix) ||
		!strings.Contains(r.Summary, `bookmark "feat"`) {
		t.Fatalf("record after refusal = %+v", r)
	}
	// Once the bookmark exists, the report applies as usual.
	setGit(&rec, bookmarks(t, "feat"))
	rec.Environment = playpens(rec, t.TempDir())
	applied, skipped = v.run(rec)
	if len(applied) != 1 || applied[0].From != "WAITING" || applied[0].To != "IN_PROGRESS" ||
		applied[0].Publish != PublishAwaiting {
		t.Fatalf("after fix: applied %+v, skipped %+v", applied, skipped)
	}
}

// A question: summary reworded by hand is still a question: the phase stays, and the worker's
// next report is read as before.
func TestRewordedQuestionKeepsItsPhase(t *testing.T) {
	t.Parallel()
	ws := sandboxedWS(t, waitingReport)
	v := newVault(t)
	v.add("w", "state: IN_PROGRESS\nkind: issue\ntitle: t\nharness: box\nws: "+ws+"\n")
	rec := sandboxedDeps(t, bookmarks(t, "feat"))
	v.run(rec)
	if r := v.get("w"); r.Phase != record.PhaseQuestion {
		t.Fatalf("record %+v", r)
	}
	if _, err := v.store.Update(t.Context(), date, "test", "w", func(r *record.Record) error {
		r.Summary = "the database one" // reworded by hand
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	before := v.all()
	if applied, _ := v.run(rec); len(applied) != 0 || v.all() != before {
		t.Fatalf("applied %+v", applied)
	}
	if err := os.WriteFile(filepath.Join(ws, publish.ReportFile), []byte(reviewReport), 0o644); err != nil {
		t.Fatal(err)
	}
	applied, skipped := v.run(rec)
	if len(applied) != 1 || applied[0].From != "WAITING" || applied[0].To != "IN_PROGRESS" {
		t.Fatalf("applied %+v, skipped %+v", applied, skipped)
	}
	if r := v.get("w"); r.Phase != record.PhaseAwaiting {
		t.Errorf("record %+v", r)
	}
}

// A refused report's summary reworded by hand stays, whatever its worker does now, until the report
// is refused for another reason; it is still applied once it passes.
func TestRewordedRefusalIsKept(t *testing.T) {
	t.Parallel()
	ws := sandboxedWS(t, reviewReport)
	rx := rextest.New(t)
	rx.Edit(func(s *rextest.State) {
		s.Agent(rex.Agent{Kind: "claude", Name: "r-1", Workspace: "w1", Tab: "w1/t1", Pane: "w1/p1", Status: rex.Idle})
	})
	v := newVault(t)
	v.add("w", "state: IN_PROGRESS\nkind: issue\ntitle: t\nharness: box\npane: w1/p1\nws: "+ws+"\n")
	rec := sandboxedDeps(t, bookmarks(t))
	rec.Rex = rx.Client()
	v.run(rec)
	if r := v.get("w"); r.Phase != record.PhaseRefusedReport {
		t.Fatalf("record %+v", r)
	}
	if _, err := v.store.Update(t.Context(), date, "test", "w", func(r *record.Record) error {
		return r.Move(note.Waiting, "it forgot its bookmark", date)
	}); err != nil {
		t.Fatal(err)
	}
	before := v.all()
	gone := rec
	gone.Rex = rextest.New(t).Client()
	unread := rec
	setGit(&unread, func(context.Context, ...string) ([]byte, error) { return nil, errors.New("down") })
	unread.Environment = playpens(unread, t.TempDir())
	for name, d := range map[string]Deps{"idle": rec, "gone": gone, "unchecked": unread} {
		if applied, _ := v.run(d); len(applied) != 0 || v.all() != before {
			t.Errorf("%s: applied %+v", name, applied)
		}
	}
	if err := os.WriteFile(filepath.Join(ws, publish.ReportFile), []byte(`{"state":"WAITING","summary":"which db?"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if v.run(rec); !strings.Contains(v.get("w").Summary, "must start with question:") {
		t.Errorf("another reason: summary %q", v.get("w").Summary)
	}
	if err := os.WriteFile(filepath.Join(ws, publish.ReportFile), []byte(reviewReport), 0o644); err != nil {
		t.Fatal(err)
	}
	setGit(&rec, bookmarks(t, "feat"))
	rec.Environment = playpens(rec, t.TempDir())
	if applied, _ := v.run(rec); len(applied) != 1 || applied[0].Publish != PublishAwaiting {
		t.Errorf("passing: applied %+v", applied)
	}
}

// A record refused before its reason was kept has that written, and its summary, which may be
// reworded, left as it is.
func TestOldRefusalKeepsItsSummary(t *testing.T) {
	t.Parallel()
	ws := sandboxedWS(t, reviewReport)
	v := newVault(t)
	v.add("w", "state: WAITING\nkind: issue\ntitle: t\nharness: box\npane: w1/p1\nws: "+ws+"\nphase: refused-report\nsummary: mine\n")
	rec := sandboxedDeps(t, bookmarks(t))
	// A report that cannot be checked gives no reason to keep: the real one would then differ.
	down := rec
	setGit(&down, func(context.Context, ...string) ([]byte, error) { return nil, errors.New("down") })
	down.Environment = playpens(down, t.TempDir())
	unread := v.all()
	if applied, _ := v.run(down); len(applied) != 0 || v.all() != unread {
		t.Errorf("unchecked: applied %+v, record %+v", applied, v.get("w"))
	}
	v.run(rec)
	if r := v.get("w"); r.Summary != "mine" || r.Phase != record.PhaseRefusedReport || !strings.Contains(r.Gate, `bookmark "feat"`) {
		t.Errorf("record %+v", r)
	}
	before := v.all()
	if applied, _ := v.run(rec); len(applied) != 0 || v.all() != before {
		t.Errorf("applied %+v", applied)
	}
}

// `worklog publish` on such a record says why nothing was published, on the call that writes the
// reason too, which leaves the summary as it is.
func TestPublishOfAnOldRefusalSaysWhy(t *testing.T) {
	t.Parallel()
	ws := sandboxedWS(t, reviewReport)
	v := newVault(t)
	v.add("r-7", "state: WAITING\nkind: issue\ntitle: t\nharness: box\npane: w1/p1\nws: "+ws+"\nphase: refused-report\nsummary: mine\n")
	d := sandboxedDeps(t, bookmarks(t))
	d.Publish = func(string) config.Publish { return config.Publish{} }
	if _, err := v.publish(d, false); err == nil || !strings.Contains(err.Error(), `bookmark "feat"`) {
		t.Errorf("publish: %v, want the report's refusal", err)
	}
	if r := v.get("r-7"); r.Summary != "mine" || r.Phase != record.PhaseRefusedReport || !strings.Contains(r.Gate, `bookmark "feat"`) {
		t.Errorf("record %+v", r)
	}
}

// A refusal keeps the hash of the report applied before it: once that file passes again, as when a
// check that failed for no fault of its own does, it is not applied a second time.
func TestRefusalKeepsTheAppliedReport(t *testing.T) {
	t.Parallel()
	ws := sandboxedWS(t, reviewReport)
	v := newVault(t)
	v.add("w", "state: IN_PROGRESS\nkind: issue\ntitle: t\nharness: box\npane: w1/p1\nws: "+ws+"\n")
	rec := sandboxedDeps(t, bookmarks(t, "feat"))
	v.run(rec)
	applied := v.get("w").Report
	if _, err := v.store.Update(t.Context(), date, "test", "w", func(r *record.Record) error {
		if err := r.Move(note.InReview, "in review", date); err != nil {
			return err
		}
		r.Reach(record.PhasePublished, "", "")
		return r.Move(note.InProgress, "comments", date) // back to its worker
	}); err != nil {
		t.Fatal(err)
	}
	down := rec
	setGit(&down, func(context.Context, ...string) ([]byte, error) { return nil, errors.New("down") })
	down.Environment = playpens(down, t.TempDir())
	down.Rex = rextest.New(t).Client() // its worker is gone
	v.run(down)
	if r := v.get("w"); r.Phase != record.PhaseRefusedReport || r.Report != applied {
		t.Fatalf("refused: %+v", r)
	}
	if v.run(rec); v.get("w").State != note.Waiting {
		t.Errorf("applied again: %+v", v.get("w"))
	}
}

// A record refresh moved to WAITING because its worker stalled or exited is read again: the
// report its worker writes later is applied.
func TestStoppedWorkersLaterReportIsApplied(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ name, summary string }{
		{"stalled", "stalled: worker idle in pane w1/p1"},
		{"exited", "worker exited: pane w1/p1 is gone"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			ws := sandboxedWS(t, reviewReport)
			v := newVault(t)
			v.add("w", "state: WAITING\nkind: issue\ntitle: t\nharness: box\npane: w1/p1\nws: "+ws+"\nphase: "+c.name+"\nsummary: \""+c.summary+"\"\n")
			rec := sandboxedDeps(t, bookmarks(t, "feat"))
			if got := v.reports(rec, "w"); got["w"] == "" {
				t.Errorf("Reports = %v, want w", got)
			}
			applied, skipped := v.run(rec)
			if len(applied) != 1 || applied[0].From != "WAITING" || applied[0].To != "IN_PROGRESS" ||
				applied[0].Publish != PublishAwaiting {
				t.Fatalf("applied %+v, skipped %+v", applied, skipped)
			}
			if r := v.get("w"); r.State != note.InProgress || r.Phase != record.PhaseAwaiting || r.Report == "" {
				t.Errorf("record %+v", r)
			}
		})
	}
}

// A worker that is gone, leaving a report that fails a check, waits with that reason, and the
// report is read until it passes.
func TestExitedWorkersRefusedReportSaysWhy(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ name, fm string }{
		{"gone while in progress", "state: IN_PROGRESS\n"},
		{"gone while stalled", "state: WAITING\nphase: stalled\nsummary: \"stalled: worker idle in pane w1/p1\"\n"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			ws := sandboxedWS(t, reviewReport)
			v := newVault(t)
			v.add("w", c.fm+"kind: issue\ntitle: t\nharness: box\npane: w1/p1\nws: "+ws+"\n")
			rec := sandboxedDeps(t, bookmarks(t))

			v.run(rec)
			r := v.get("w")
			if r.State != note.Waiting || r.Phase != record.PhaseRefusedReport || !strings.HasPrefix(r.Summary, ReportRefusedPrefix) ||
				!strings.Contains(r.Summary, `bookmark "feat": the clone has no such bookmark`) ||
				!strings.HasSuffix(r.Summary, "worker exited: pane w1/p1 is gone") || !r.WaitsOnDeveloper() {
				t.Fatalf("record %+v", r)
			}
			before := v.all()
			if applied, _ := v.run(rec); len(applied) != 0 || v.all() != before {
				t.Errorf("applied %+v", applied)
			}
			setGit(&rec, bookmarks(t, "feat"))
			rec.Environment = playpens(rec, t.TempDir())
			applied, skipped := v.run(rec)
			if len(applied) != 1 || applied[0].To != "IN_PROGRESS" || applied[0].Publish != PublishAwaiting {
				t.Fatalf("after fix: applied %+v, skipped %+v", applied, skipped)
			}
		})
	}
}

// A WAITING record with a summary set by hand is left alone, whatever its checkout holds.
func TestHandWrittenSummaryIsLeftAlone(t *testing.T) {
	t.Parallel()
	ws := sandboxedWS(t, reviewReport)
	v := newVault(t)
	v.add("w", "state: WAITING\nkind: issue\ntitle: t\nharness: box\npane: w1/p1\nws: "+ws+"\nsummary: waiting on design\n")
	before := v.all()
	if applied, _ := v.run(sandboxedDeps(t, bookmarks(t, "feat"))); len(applied) != 0 || v.all() != before {
		t.Errorf("applied %+v, vault changed:\n%s", applied, v.all())
	}
}

// A rex that cannot say what the worker does leaves a refused record's summary as it is, rather
// than calling a gone worker idle.
func TestRefusedReportSummaryKeptWhenRexFails(t *testing.T) {
	t.Parallel()
	ws := sandboxedWS(t, reviewReport)
	v := newVault(t)
	v.add("w", "state: WAITING\nkind: issue\ntitle: t\nharness: box\npane: w1/p1\nws: "+ws+"\nphase: refused-report\ngate: \"report skipped: old\"\nsummary: \"stalled: report skipped: old; worker exited: pane w1/p1 is gone\"\n")
	rec := sandboxedDeps(t, bookmarks(t))
	rec.Rex = rex.New(filepath.Join(t.TempDir(), "no-rex"), nil)
	before := v.all()
	if applied, _ := v.run(rec); len(applied) != 0 || v.all() != before {
		t.Errorf("applied %+v, vault:\n%s", applied, v.all())
	}
}

// playpen is playpen's environment for d's projects and git, its state in state.
func playpen(d Deps, state string) environment.Environment {
	return sandbox.New(config.Config{Projects: d.Projects}, hosttools.Tools{
		Git: func(ctx context.Context, _ string, args ...string) ([]byte, error) {
			return d.as("o/r").Git(ctx, args...)
		},
	}, sandbox.Paths{Dir: state})
}

// playpens has every run of d's work in playpen.
func playpens(d Deps, state string) environment.Runs {
	return environment.Set{Default: playpen(d, state)}
}

// A report refused for what its file is, or not there, says so, and is told from one that could not
// be read.
func TestReadReportSaysWhatItsFileIs(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name, reason string
		refused      bool
		unchecked    bool // for no fault of the report's
		make         func(t *testing.T, file string) error
	}{
		{"none", "no report yet", false, false, func(*testing.T, string) error { return nil }},
		{"a symlink", "report skipped: the report path is a symlink or not a regular file", true, false, func(t *testing.T, file string) error {
			secret := filepath.Join(t.TempDir(), "secret")
			return errors.Join(os.WriteFile(secret, []byte(waitingReport), 0o644), os.Symlink(secret, file))
		}},
		{"a directory", "report skipped: the report path is a symlink or not a regular file", true, false, func(_ *testing.T, file string) error {
			return os.Mkdir(file, 0o755)
		}},
		{"oversized", fmt.Sprintf("report skipped: the report is over %d bytes", publish.MaxReportSize), true, false, func(_ *testing.T, file string) error {
			return os.WriteFile(file, []byte(strings.Repeat(" ", publish.MaxReportSize+1)), 0o644)
		}},
		{"unreadable", "report skipped: open ", true, true, func(_ *testing.T, file string) error {
			return os.WriteFile(file, []byte(waitingReport), 0)
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			ws := sandboxedWS(t, "")
			file := filepath.Join(ws, publish.ReportFile)
			if err := errors.Join(os.Mkdir(filepath.Dir(file), 0o755), c.make(t, file)); err != nil {
				t.Fatal(err)
			}
			r := sandboxedDeps(t, bookmarks(t)).readReport(t.Context(), &record.Record{AgentRun: record.AgentRun{WS: ws}}, "")
			if !strings.HasPrefix(r.reason, c.reason) || r.refused != c.refused || r.unchecked != c.unchecked {
				t.Errorf("read %+v, want %q", r, c.reason)
			}
		})
	}
}

// listed counts the listings of a run's branches.
type listed struct {
	environment.Collected
	n *int
}

func (l listed) Branches(ctx context.Context) ([]string, error) {
	*l.n++
	return l.Collected.Branches(ctx)
}

type listing struct {
	environment.Runs
	n *int
}

func (l listing) Collect(c environment.Placed) environment.Collected {
	return listed{l.Runs.Collect(c), l.n}
}

// The run's branches are listed once for all of a report's bookmarks, and not for a report with none.
func TestReadReportListsBranchesOnce(t *testing.T) {
	t.Parallel()
	for report, want := range map[string]int{
		`{"state":"IN_REVIEW","summary":"s","changes":[{"bookmark":"a","title":"T","body":"B"},{"bookmark":"b","title":"T","body":"B"}]}`: 1,
		waitingReport: 0,
	} {
		n := 0
		d := sandboxedDeps(t, bookmarks(t, "a", "b"))
		d.Environment = listing{d.Environment, &n}
		r := d.readReport(t.Context(), &record.Record{AgentRun: record.AgentRun{WS: sandboxedWS(t, report)}}, "")
		if r.reason != "" || n != want {
			t.Errorf("%s: %q, listed %d times, want %d", report, r.reason, n, want)
		}
	}
}

// A run the configuration no longer sandboxes is warned of when it has a report nobody will read,
// or waits on the publisher, and is left as it is. Any other unsandboxed run is not.
func TestUnboxedRunIsWarnedOf(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		harness, report, keys string
		want                  bool
	}{
		"a report not read":       {"plain", waitingReport, "", true},
		"awaiting publication":    {"plain", "", "phase: awaiting\nreport: h\n", true},
		"no report":               {"plain", "", "", false},
		"sandboxed, a bad report": {"box", "{", "", false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			v := newVault(t)
			v.add("w", "state: IN_PROGRESS\nkind: issue\ntitle: t\nharness: "+c.harness+"\nws: "+sandboxedWS(t, c.report)+"\n"+c.keys)
			d, before := sandboxedDeps(t, bookmarks(t)), v.all()
			d.Store, d.Date = v.store, date
			res, err := d.Settle(t.Context(), v.get("w"), nil, Ask{})
			if err != nil {
				t.Fatal(err)
			}
			if got := len(res.Warnings) == 1 && strings.Contains(res.Warnings[0], "no longer is"); got != c.want || !c.want && len(res.Warnings) != 0 {
				t.Errorf("warnings %q, want one: %v", res.Warnings, c.want)
			}
			if v.all() != before {
				t.Errorf("the vault changed:\n%s", v.all())
			}
		})
	}
}
