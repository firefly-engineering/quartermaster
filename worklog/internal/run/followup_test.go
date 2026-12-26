package run

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/firefly-engineering/quartermaster/internal/tracker"
	"github.com/firefly-engineering/quartermaster/internal/tracker/trackertest"
	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
	"github.com/firefly-engineering/quartermaster/worklog/internal/publish"
	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
)

// reportOf writes the worker's report of rep in e's clone.
func (e *pubEnv) reportOf(rep publish.Report) {
	e.t.Helper()
	b, err := json.Marshal(rep)
	if err != nil {
		e.t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(e.ws, ".quartermaster"), 0o755); err != nil {
		e.t.Fatal(err)
	}
	e.write(filepath.Join(e.ws, publish.ReportFile), string(b))
}

func followupEnv(t *testing.T) (*pubEnv, *trackertest.Fake) {
	t.Helper()
	e := newPubEnv(t)
	f := trackertest.New(t)
	e.rec.Filer = f
	repos := map[string]config.Project{"o/other": {}, "o/lin": {Linear: &config.LinearTeam{Team: "acme/ENG"}}}
	for k, v := range e.rec.Projects.Repos {
		repos[k] = v
	}
	e.rec.Projects.Repos = repos
	e.commit("main", "feat", map[string]string{"a.txt": "a\n"})
	return e, f
}

func TestRefreshFilesFollowups(t *testing.T) {
	t.Parallel()
	e, f := followupEnv(t)
	e.reportOf(publish.Report{State: publish.ReportInReview, Summary: "done", Changes: []publish.Change{{Bookmark: "feat", Title: "a", Body: "b"}},
		Followups: []publish.ReportFollowup{
			{Title: "ping @bob", Body: "Thanks @alice. Fixes #1.\n\n<img src=x>"},
			{Title: "other", Body: "b", Repo: "o/other"},
			{Title: "elsewhere", Body: "b", Repo: "x/y"},
		}})
	applied, skipped := e.v.run(e.rec)
	if len(applied) != 1 || applied[0].Publish != "published" || len(applied[0].Followups) != 3 {
		t.Fatalf("applied %+v\nskipped %+v", applied, skipped)
	}
	got := f.Filed()
	if len(got) != 3 || got[0].Project != "o/r" || got[1].Project != "o/other" || got[2].Project != "o/r" {
		t.Fatalf("filed %+v", got)
	}
	if got[0].Title != "ping `@bob`" || strings.Join(got[0].Labels, " ") != "needs-triage from-agent" {
		t.Errorf("first %+v", got[0])
	}
	for _, want := range []string{"[o/r#7](https://github.com/o/r/issues/7) (worklog record r-7)", got[0].Marker, "`@alice`", "Fixes `#1`.", "&lt;img"} {
		if !strings.Contains(got[0].Body, want) {
			t.Errorf("body lacks %q:\n%s", want, got[0].Body)
		}
	}
	if !strings.Contains(got[2].Body, "The worker meant this for `x/y`.") {
		t.Errorf("body %s", got[2].Body)
	}
	r := e.v.get("r-7")
	if len(r.Followups) != 3 || r.Followups[1].URL != got[1].URL || r.Followups[0].Body != "" || r.Followups[0].Pending {
		t.Errorf("record %+v", r.Followups)
	}
	for _, want := range []string{"## Follow-ups", got[0].URL, got[1].URL, got[2].URL} {
		if !strings.Contains(e.gh.prs[0].body, want) {
			t.Errorf("PR body lacks %q:\n%s", want, e.gh.prs[0].body)
		}
	}
}

// A filing that fails holds nothing back, and the next refresh files it once and links it.
func TestRefreshRetriesAFailedFiling(t *testing.T) {
	t.Parallel()
	e, f := followupEnv(t)
	f.FailFile("o/r", errors.New("HTTP 500"))
	e.reportOf(publish.Report{State: publish.ReportInReview, Summary: "done", Changes: []publish.Change{{Bookmark: "feat", Title: "a", Body: "b"}},
		Followups: []publish.ReportFollowup{{Title: "later: \"x\"", Body: "  indented\n\ttab\n---\nend"}}})
	applied, _ := e.v.run(e.rec)
	r := e.v.get("r-7")
	if len(applied) != 1 || r.State != note.InReview || len(r.Followups) != 1 || r.Followups[0].URL != "" || !r.Followups[0].Pending {
		t.Fatalf("applied %+v, record %+v", applied, r.Followups)
	}
	if !strings.Contains(e.gh.prs[0].body, "(not filed)") {
		t.Errorf("PR body %s", e.gh.prs[0].body)
	}
	f.FailFile("o/r", nil)
	e.v.run(e.rec)
	e.v.run(e.rec)
	r = e.v.get("r-7")
	got := f.Filed()
	if len(got) != 1 || r.Followups[0].URL != got[0].URL || r.Followups[0].Pending || r.Followups[0].Body != "" {
		t.Fatalf("filed %+v, record %+v", got, r.Followups)
	}
	if !strings.Contains(got[0].Body, "  indented\n\ttab\n---\nend") {
		t.Errorf("the text did not survive the record: %q", got[0].Body)
	}
	if body := e.gh.prs[0].body; !strings.Contains(body, got[0].URL) || strings.Contains(body, "(not filed)") {
		t.Errorf("PR body %s", body)
	}
}

// A WAITING report files its follow-ups too, and a Linear project's are only listed.
func TestRefreshFollowupsOfAWaitingReport(t *testing.T) {
	t.Parallel()
	for _, linear := range []bool{false, true} {
		e, f := followupEnv(t)
		if linear {
			e.rec.Projects.Repos["o/r"] = config.Project{Path: e.project, Linear: &config.LinearTeam{Team: "acme/ENG"}}
		}
		e.reportOf(publish.Report{State: publish.ReportWaiting, Summary: "stuck: x", Followups: []publish.ReportFollowup{{Title: "t", Body: "b", Repo: "o/lin"}}})
		e.v.run(e.rec)
		r := e.v.get("r-7")
		if r.State != note.Waiting || len(r.Followups) != 1 || r.Followups[0].Repo != "o/r" || r.Followups[0].Pending {
			t.Fatalf("linear %v: record %+v", linear, r)
		}
		if n := len(f.Filed()); linear && n != 0 || !linear && (n != 1 || f.Filed()[0].Marker == "") {
			t.Errorf("linear %v: filed %+v", linear, f.Filed())
		}
		if linear && r.Followups[0].URL != "" {
			t.Errorf("record %+v", r.Followups)
		}
	}
}

// Two callers over the same reported run, started together, file one issue: the second waits on
// the run lock and reads what the first wrote.
func TestConcurrentSettlesFileFollowupOnce(t *testing.T) {
	t.Parallel()
	e, f := followupEnv(t)
	e.reportOf(publish.Report{State: publish.ReportWaiting, Summary: "question: x?",
		Followups: []publish.ReportFollowup{{Title: "found bug", Body: "details"}}})
	recs := e.v.list()
	second := make(chan settled)
	go func() {
		s, err := e.v.settleRead(t.Context(), e.rec, recs)
		if err != nil {
			t.Error(err)
		}
		second <- s
	}()
	one, err := e.v.settleRead(t.Context(), e.rec, recs)
	if err != nil {
		t.Fatal(err)
	}
	two := <-second
	if got := f.Filed(); len(got) != 1 {
		t.Fatalf("filed %d issues, want 1: %+v", len(got), got)
	}
	if applied := append(one.applied, two.applied...); len(applied) != 1 {
		t.Errorf("applied %+v, want one", applied)
	}
}

// filerThen files as the fake does, then calls then.
type filerThen struct {
	*trackertest.Fake
	then func()
}

func (f filerThen) File(ctx context.Context, project string, is tracker.NewIssue) (string, error) {
	url, err := f.Fake.File(ctx, project, is)
	f.then()
	return url, err
}

// `worklog publish` files an owed follow-up of a record that is gone by the time it is written:
// why nothing was published names the issue, which no record does.
func TestPublishNamesAFollowupItCouldNotRecord(t *testing.T) {
	t.Parallel()
	e, f := followupEnv(t)
	if _, err := e.v.store.Update(t.Context(), date, "test", "r-7", func(r *record.Record) error {
		r.Followups = []record.Followup{{Key: "h/1", Repo: "o/r", Title: "found", Body: "b\nmarker\n", Pending: true}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	e.rec.Filer = filerThen{f, func() {
		if err := os.Remove(e.v.store.Path("r-7")); err != nil {
			t.Error(err)
		}
	}}
	applied, err := e.v.publish(e.rec, false)
	if len(f.Filed()) != 1 {
		t.Fatalf("filed %+v", f.Filed())
	}
	if err == nil || len(applied) != 0 || !strings.Contains(err.Error(), "it is gone") || !strings.Contains(err.Error(), "filed "+f.Filed()[0].URL) {
		t.Errorf("applied %+v, err %v", applied, err)
	}
}
