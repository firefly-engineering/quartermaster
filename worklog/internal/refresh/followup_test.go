package refresh

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/firefly-engineering/quartermaster/internal/tracker/trackertest"
	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
	"github.com/firefly-engineering/quartermaster/worklog/internal/publish"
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
	e.rec.Run.Filer = f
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

// Two refreshes over the same reported run, started together, file one issue: the second waits on
// the run lock and reads what the first wrote.
func TestRefreshTwoGatherersFileFollowupOnce(t *testing.T) {
	t.Parallel()
	e, f := followupEnv(t)
	e.rec.Run.Store = e.v.store
	e.reportOf(publish.Report{State: publish.ReportWaiting, Summary: "question: x?",
		Followups: []publish.ReportFollowup{{Title: "found bug", Body: "details"}}})
	recs, err := e.v.store.List(nil)
	if err != nil {
		t.Fatal(err)
	}
	p1 := e.rec.Gather(t.Context(), recs)
	second := make(chan Plan)
	go func() { second <- e.rec.Gather(t.Context(), recs) }()
	if applied, _, err := e.v.apply(p1); err != nil || len(applied) != 1 {
		t.Fatalf("first: applied %+v, %v", applied, err)
	}
	p2 := <-second
	defer p2.Close()
	if got := f.Filed(); len(got) != 1 {
		t.Fatalf("filed %d issues, want 1: %+v", len(got), got)
	}
	if len(p2.moves) != 0 {
		t.Errorf("second plan moves %+v, want none", p2.moves)
	}
}
