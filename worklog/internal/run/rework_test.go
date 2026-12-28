package run

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/firefly-engineering/quartermaster/internal/rex"
	"github.com/firefly-engineering/quartermaster/internal/rex/rextest"
	"github.com/firefly-engineering/quartermaster/internal/tracker"
	"github.com/firefly-engineering/quartermaster/internal/tracker/trackertest"
	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/dispatch"
	"github.com/firefly-engineering/quartermaster/worklog/internal/environment"
	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
	"github.com/firefly-engineering/quartermaster/worklog/internal/publish"
	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
)

const reworkerPane = "w1/p7"

// reworkEnv is pubEnv with a rework stage: the first implementation committed on feat in the
// run's clone, a fake dispatch of reworks that clones a second checkout and records each, its
// agent in rex, the ticket and a follow-up filer.
type reworkEnv struct {
	*pubEnv
	rx     *rextest.Fake
	filer  *trackertest.Fake
	stages config.Stages
	calls  []dispatch.ReworkRun
	first  string // the first implementation's checkout
	second string // the rework's
	fail   error  // what the next dispatch of a rework fails with
}

func newReworkEnv(t *testing.T) *reworkEnv {
	t.Helper()
	e := &reworkEnv{pubEnv: newPubEnv(t), stages: config.Stages{Rework: &config.ReworkStage{}}}
	e.first, e.second = e.ws, filepath.Join(filepath.Dir(e.ws), "issue-7+rework")
	e.rec.Stages = func(string) config.Stages { return e.stages }
	e.rec.OptOutLabel = config.DefaultOptOutLabel
	trk := trackertest.New(t)
	trk.Add(tracker.Issue{Ref: ticketRef, Title: "Add a", Body: "Please add a."})
	e.rec.Tracker, e.filer = trk, trk
	e.rec.Filer = trk
	rx := rextest.New(t)
	rx.Edit(func(s *rextest.State) {
		s.Agent(rex.Agent{Kind: "claude", Name: "r-7", Workspace: "w1", Tab: "w1/t7", Pane: reworkerPane, Status: rex.Working})
	})
	e.rx, e.rec.Rex = rx, rx.Client()
	e.rec.Rework = func(_ context.Context, r dispatch.ReworkRun) (dispatch.Started, error) {
		if err := e.fail; err != nil {
			return dispatch.Started{}, err
		}
		e.calls = append(e.calls, r)
		e.clone("issue-7+rework", true)
		return dispatch.Started{Pane: reworkerPane, Model: "m2", Harness: "box", Session: "s2", Account: "a", Workspace: e.second}, nil
	}
	return e
}

// reportIn has the agent of checkout ws commit body to a.txt on feat and write rep, with feat as
// its change unless rep keeps the first.
func (e *reworkEnv) reportIn(ws, body string, rep publish.Report) {
	e.t.Helper()
	was := e.ws
	e.ws = ws
	defer func() { e.ws = was }()
	if body != "" {
		e.commit("main", "feat", map[string]string{"a.txt": body})
	}
	rep.State = publish.ReportInReview
	if rep.Summary == "" {
		rep.Summary = "done"
	}
	if rep.KeepFirst == "" {
		rep.Changes = []publish.Change{{Bookmark: "feat", Title: "feat: a", Body: "Adds a."}}
	}
	e.reportOf(rep)
}

func followup(title string) []publish.ReportFollowup {
	return []publish.ReportFollowup{{Title: title, Body: "b"}}
}

// reworking has the first implementer report, and refreshes, which starts the rework.
func (e *reworkEnv) reworking() {
	e.t.Helper()
	e.reportIn(e.first, "first\n", publish.Report{Lessons: "the parser is [odd](https://x.example)", Followups: followup("first found")})
	a, s := e.v.run(e.rec)
	applied1(e.t, a, s, PublishRework)
}

// refreshed refreshes, wanting one change that publishes as publishes says.
func (e *reworkEnv) refreshed(publishes string) {
	e.t.Helper()
	a, s := e.v.run(e.rec)
	applied1(e.t, a, s, publishes)
}

func (e *reworkEnv) stop() {
	e.rx.Edit(func(s *rextest.State) {
		for _, sess := range s.Sessions {
			for i := range sess.Blocks {
				sess.Blocks[i].Status = rex.Idle
			}
		}
	})
}

func (e *reworkEnv) filedTitles() []string {
	var out []string
	for _, f := range e.filer.Filed() {
		out = append(out, f.Title)
	}
	return out
}

func (e *reworkEnv) originFile(path string) string {
	e.t.Helper()
	return e.do(e.git, "", "--git-dir", e.origin, "show", "feat:"+path)
}

// A valid first report starts one rework in a second checkout; its changes are what is
// published, the first's are never pushed, only its follow-ups are filed, and both checkouts go.
func TestReworkAdopted(t *testing.T) {
	t.Parallel()
	e := newReworkEnv(t)
	e.reworking()

	r := e.v.get("r-7")
	if r.State != note.InProgress || r.Phase != record.PhaseWorking || r.Stage != record.StageRework || !r.AgentRunning() ||
		r.WS != e.second || r.SpareWS != e.first || r.Pane != reworkerPane || !r.Unattended || r.Model != "m2" || r.Session != "s2" ||
		r.Report != "" || r.Rework == nil || r.Rework.Outcome != "" || r.Rework.Report == "" {
		t.Fatalf("record %+v, rework %+v", r, r.Rework)
	}
	if len(e.calls) != 1 || e.originHas("feat") != "" {
		t.Fatalf("%d reworks, pushed %q", len(e.calls), e.originHas("feat"))
	}
	got := e.calls[0]
	lessons, diff := string(got.Files[publish.LessonsFile]), string(got.Files[publish.FirstDiffFile])
	if got.Record.WS != e.first || got.Tier != r.Tier || lessons != "the parser is odd\n" || !strings.Contains(diff, "+first") {
		t.Errorf("rework %+v\nlessons %q\ndiff %s", got, lessons, diff)
	}
	// The lessons are a file, never the prompt's.
	if about := got.About("/first"); !strings.Contains(about, "/first") || strings.Contains(about, "parser") {
		t.Errorf("about:\n%s", about)
	}
	// `worklog publish` does not publish the first while the rework works.
	if _, err := e.v.publish(e.rec, false); err == nil || e.originHas("feat") != "" {
		t.Fatalf("published while reworking: %v", err)
	}
	// Nothing of the first's report is taken for the rework's, however often refreshed.
	for range 2 {
		if a, s := e.v.run(e.rec); len(a) != 0 {
			t.Fatalf("applied %+v\nskipped %+v", a, s)
		}
	}

	e.reportIn(e.second, "second\n", publish.Report{Followups: followup("second found"), Lessons: "ignored"})
	e.refreshed(PublishDone)
	r = e.v.get("r-7")
	if r.State != note.InReview || r.WS != e.second || r.Rework.Outcome != publish.ReworkAdopted || len(e.calls) != 1 {
		t.Fatalf("%d reworks, record %+v", len(e.calls), r)
	}
	if got := e.originFile("a.txt"); got != "second\n" {
		t.Errorf("published %q", got)
	}
	if body := e.gh.prs[0].body; !strings.Contains(body, "A second agent reworked this change") {
		t.Errorf("body:\n%s", body)
	}
	if got := e.filedTitles(); !slices.Equal(got, []string{"second found"}) {
		t.Errorf("filed %v", got)
	}

	// The spare checkout can go, then the run's own once it is finished.
	e.released(e.first)
	if reason := e.rec.RemoveCheckout(t.Context(), e.v.get("r-7"), e.second); reason != "" {
		t.Error(reason)
	}
	if _, err := os.Stat(e.second); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the second checkout stays: %v", err)
	}
}

// set edits the run's record.
func (e *reworkEnv) set(edit func(*record.Record)) {
	e.t.Helper()
	if _, err := e.v.store.Mutate(e.t.Context(), date, "test", func(tx *record.Tx) (string, error) {
		r, err := tx.Get("r-7")
		if err != nil {
			return "", err
		}
		edit(r)
		return "edited", tx.Update(r)
	}); err != nil {
		e.t.Fatal(err)
	}
}

// released does what the reconciler does of a published run: its tab closed, it removes the
// spare checkout, which must be spare, and drops both from the record.
func (e *reworkEnv) released(spare string) {
	e.t.Helper()
	if r := e.v.get("r-7"); r.SpareWS != spare {
		e.t.Fatalf("the spare checkout is %q, want %q", r.SpareWS, spare)
	}
	if reason := e.rec.RemoveCheckout(e.t.Context(), e.v.get("r-7"), spare); reason != "" {
		e.t.Fatal(reason)
	}
	if _, err := os.Stat(spare); !errors.Is(err, os.ErrNotExist) {
		e.t.Errorf("the spare checkout stays: %v", err)
	}
	e.set(func(r *record.Record) { r.Pane, r.SpareWS = "", "" })
}

// keep_first publishes the first implementation, saying why, and files its follow-ups and the
// rework's.
func TestReworkKeepFirst(t *testing.T) {
	t.Parallel()
	e := newReworkEnv(t)
	e.reworking()
	e.reportIn(e.second, "", publish.Report{KeepFirst: "simpler, ask @mallory, fixes #3", Followups: followup("kept found")})
	e.refreshed(PublishAwaiting)
	r := e.v.get("r-7")
	if r.Phase != record.PhaseAwaiting || r.AgentRunning() || r.Stage != record.StageImplement || r.WS != e.first || r.SpareWS != e.second ||
		r.Session != "" || r.Rework.Outcome != publish.ReworkKept || r.Report != r.Rework.Report {
		t.Fatalf("record %+v, rework %+v", r, r.Rework)
	}
	e.stop()
	e.refreshed(PublishDone)
	if got := e.originFile("a.txt"); got != "first\n" {
		t.Errorf("published %q", got)
	}
	body := e.gh.prs[0].body
	for _, want := range []string{"kept the first implementation. Its reason: simpler, ask `@mallory`,", "`#3`"} {
		if !strings.Contains(body, want) {
			t.Errorf("the body lacks %q:\n%s", want, body)
		}
	}
	if got := e.filedTitles(); !slices.Equal(got, []string{"kept found", "first found"}) || len(e.calls) != 1 {
		t.Errorf("%d reworks, filed %v", len(e.calls), got)
	}
	e.released(e.second)
}

// A rework's refused report falls back to the first implementation once its agent has stopped,
// and says so on the record. So does a report that keeps the first and gives changes too.
func TestReworkRefusedFallsBack(t *testing.T) {
	t.Parallel()
	for name, body := range map[string]string{
		"not JSON": "nonsense",
		"both":     `{"state":"IN_REVIEW","summary":"s","keep_first":"w","changes":[{"bookmark":"feat","title":"t","body":""}]}`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newReworkEnv(t)
			e.reworking()
			if err := os.MkdirAll(filepath.Join(e.second, publish.ReportDir), 0o755); err != nil {
				t.Fatal(err)
			}
			e.write(filepath.Join(e.second, publish.ReportFile), body)
			// The agent may still be writing it.
			if a, s := e.v.run(e.rec); len(a) != 0 {
				t.Fatalf("applied %+v\nskipped %+v", a, s)
			}
			e.stop()
			e.refreshed(PublishAwaiting)
			r := e.v.get("r-7")
			if r.State != note.InProgress || r.Phase != record.PhaseAwaiting || r.WS != e.first || r.Rework.Outcome != publish.ReworkRefused ||
				r.Rework.Reason == "" || !strings.Contains(r.Summary, "the first implementation goes on") {
				t.Fatalf("record %+v, rework %+v", r, r.Rework)
			}
			e.refreshed(PublishDone)
			if got := e.originFile("a.txt"); got != "first\n" || len(e.calls) != 1 {
				t.Errorf("%d reworks, published %q", len(e.calls), got)
			}
			if !strings.Contains(e.gh.prs[0].body, "its report was refused: this is the first implementation") {
				t.Errorf("body:\n%s", e.gh.prs[0].body)
			}
			if got := e.filedTitles(); !slices.Equal(got, []string{"first found"}) {
				t.Errorf("filed %v", got)
			}
		})
	}
}

// Only a rework may keep the first implementation.
func TestKeepFirstOfNoRework(t *testing.T) {
	t.Parallel()
	e := newReworkEnv(t)
	e.reportIn(e.first, "first\n", publish.Report{KeepFirst: "no"})
	a, s := e.v.run(e.rec)
	if len(e.calls) != 0 || e.originHas("feat") != "" || !slices.ContainsFunc(s, func(s Skipped) bool { return strings.Contains(s.Reason, "only a rework") }) {
		t.Fatalf("applied %+v\nskipped %+v", a, s)
	}
}

// A rework that cannot start leaves the run awaiting, holding no slot, its follow-ups unfiled,
// for a later refresh; `publish --force` publishes the first instead.
func TestReworkDispatchFailure(t *testing.T) {
	t.Parallel()
	for _, force := range []bool{false, true} {
		t.Run(map[bool]string{false: "retried", true: "forced"}[force], func(t *testing.T) {
			t.Parallel()
			e := newReworkEnv(t)
			e.fail = errors.New("no channel")
			e.reportIn(e.first, "first\n", publish.Report{Followups: followup("first found")})
			for range 2 {
				_, s := e.v.run(e.rec)
				if !slices.ContainsFunc(s, func(s Skipped) bool { return strings.Contains(s.Reason, "dispatching the rework: no channel") }) {
					t.Fatalf("skipped %+v", s)
				}
				if r := e.v.get("r-7"); r.Phase != record.PhaseAwaiting || r.AgentRunning() || r.Stage != "" ||
					r.Rework != nil || r.SpareWS != "" || r.WS != e.first || e.originHas("feat") != "" || len(e.filedTitles()) != 0 {
					t.Fatalf("record %+v", r)
				}
			}
			e.fail = nil
			if force {
				if _, err := e.v.publish(e.rec, true); err != nil {
					t.Fatal(err)
				}
				if r := e.v.get("r-7"); r.State != note.InReview || len(e.calls) != 0 || !slices.Equal(e.filedTitles(), []string{"first found"}) {
					t.Errorf("%d reworks, record %+v", len(e.calls), r)
				}
				return
			}
			e.refreshed(PublishRework)
			if len(e.calls) != 1 {
				t.Errorf("%d reworks", len(e.calls))
			}
		})
	}
}

// A batch, an opted-out issue, a run published before and a record reworked already, which a
// claim leaves holding its spare checkout, are not reworked: each is published as it is.
func TestReworkSkipped(t *testing.T) {
	t.Parallel()
	for name, set := range map[string]func(*reworkEnv){
		"batch": func(e *reworkEnv) {
			e.v.add("b", "state: IN_PROGRESS\nkind: batch\ntitle: b\nrepo: o/r\nharness: box\nws: "+e.first+"\n")
			if err := os.Remove(e.v.store.Path("r-7")); err != nil {
				e.t.Fatal(err)
			}
		},
		"published before": func(e *reworkEnv) { e.set(func(r *record.Record) { r.Branches = []string{"feat"} }) },
		"reworked already": func(e *reworkEnv) {
			e.set(func(r *record.Record) { r.SpareWS = e.second })
		},
		"opted out": func(e *reworkEnv) {
			trk := trackertest.New(e.t)
			trk.Add(tracker.Issue{Ref: ticketRef, Title: "Add a", Labels: []string{"No-Stages"}})
			e.rec.Tracker = trk
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newReworkEnv(t)
			set(e)
			id := "r-7"
			if name == "batch" {
				id = "b"
			}
			e.reportIn(e.first, "first\n", publish.Report{})
			e.v.run(e.rec)
			if r := e.v.get(id); r.State != note.InReview || len(e.calls) != 0 {
				t.Errorf("%d reworks, record %+v", len(e.calls), r)
			}
		})
	}
}

// A rework that asks waits on the developer as any worker does, and goes on once answered.
func TestReworkQuestion(t *testing.T) {
	t.Parallel()
	e := newReworkEnv(t)
	e.reworking()
	was := e.ws
	e.ws = e.second
	e.reportOf(publish.Report{State: publish.ReportWaiting, Summary: "question: which?"})
	e.ws = was
	a, s := e.v.run(e.rec)
	r := e.v.get("r-7")
	if r.State != note.Waiting || r.Phase != record.PhaseQuestion || r.Stage != record.StageRework || r.WS != e.second {
		t.Fatalf("record %+v\napplied %+v\nskipped %+v", r, a, s)
	}
	e.reportIn(e.second, "second\n", publish.Report{})
	e.refreshed(PublishDone)
	if got := e.originFile("a.txt"); got != "second\n" || len(e.calls) != 1 {
		t.Errorf("%d reworks, published %q", len(e.calls), got)
	}
}

// A rework that stops with no report has stalled, and waits on the developer: no fallback.
func TestReworkStalled(t *testing.T) {
	t.Parallel()
	e := newReworkEnv(t)
	e.reworking()
	e.stop()
	e.v.run(e.rec)
	if r := e.v.get("r-7"); r.State != note.Waiting || r.Phase != record.PhaseStalled || r.Stage != record.StageRework ||
		r.WS != e.second || e.originHas("feat") != "" {
		t.Fatalf("record %+v", r)
	}
}

// The review reads what the rework left, not the first implementation.
func TestReworkThenReview(t *testing.T) {
	t.Parallel()
	e := newReworkEnv(t)
	rounds := 2
	e.stages.Review = &config.ReviewStage{Tier: config.ReviewTier, Rounds: &rounds}
	var reviews []dispatch.ReviewRun
	e.rec.Review = func(_ context.Context, r dispatch.ReviewRun) (string, error) {
		reviews = append(reviews, r)
		return reworkerPane, nil
	}
	e.reworking()
	if len(reviews) != 0 {
		t.Fatal("reviewed before the rework")
	}
	e.reportIn(e.second, "second\n", publish.Report{})
	e.refreshed(PublishReview)
	if len(reviews) != 1 || reviews[0].WS != e.second || !strings.Contains(string(reviews[0].Diff), "+second") ||
		strings.Contains(string(reviews[0].Diff), "+first") || len(e.calls) != 1 {
		t.Fatalf("%d reworks, reviews %+v", len(e.calls), reviews)
	}
}

// A reworked run, and one whose rework kept the first implementation, still say so in the PR's
// body once unblocked and published again, and are not reworked again.
func TestReworkSurvivesAnUnblock(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		rep  publish.Report
		body string
		want string
	}{
		"reworked":   {publish.Report{}, "second\n", "A second agent reworked this change"},
		"kept first": {publish.Report{KeepFirst: "simpler"}, "", "kept the first implementation. Its reason: simpler"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newReworkEnv(t)
			e.reworking()
			e.reportIn(e.second, c.body, c.rep)
			e.v.run(e.rec)
			e.stop()
			e.v.run(e.rec)
			r := e.v.get("r-7")
			if r.State != note.InReview {
				t.Fatalf("record %+v", r)
			}
			// The spare checkout is removed by then, so it is not what stops a second rework.
			e.released(r.SpareWS)
			e.ws = r.WS
			e.rerun()
			e.commit("feat", "feat", map[string]string{"b.txt": "b\n"})
			e.report(publish.Change{Bookmark: "feat", Title: "feat: a", Body: "Adds a, again."})
			e.refreshed(PublishDone)
			if body := e.gh.prs[0].body; !strings.Contains(body, "Adds a, again.") || !strings.Contains(body, c.want) || len(e.calls) != 1 {
				t.Errorf("%d reworks, body:\n%s", len(e.calls), body)
			}
		})
	}
}

// A rework whose report cannot be had, its project's environment not being built, is not given up for
// the first implementation, even once its agent has stopped.
func TestReworkKeptWhenItsEnvironmentFails(t *testing.T) {
	t.Parallel()
	e := newReworkEnv(t)
	e.reworking()
	e.reportIn(e.second, "second\n", publish.Report{})
	e.stop()
	built := e.rec.Environment
	e.rec.Environment = environment.Set{}
	e.v.run(e.rec)
	if r := e.v.get("r-7"); r.WS != e.second || r.Rework == nil || r.Rework.Outcome != "" {
		t.Fatalf("the rework was given up: %+v", r.AgentRun)
	}
	e.rec.Environment = built
	e.refreshed(PublishDone)
	if got := e.originFile("a.txt"); got != "second\n" {
		t.Errorf("published %q", got)
	}
}
