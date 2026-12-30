package run

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/firefly-engineering/quartermaster/internal/rex"
	"github.com/firefly-engineering/quartermaster/internal/rex/rextest"
	"github.com/firefly-engineering/quartermaster/worklog/internal/dispatch"
	"github.com/firefly-engineering/quartermaster/worklog/internal/environment"
	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
	"github.com/firefly-engineering/quartermaster/worklog/internal/publish"
	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
)

// respondEnv is reviewEnv with a cap of rounds and a fake dispatch of responders, whose agents
// work in pane responderPane.
type respondEnv struct {
	*reviewEnv
	responses []dispatch.StageRun
}

const responderPane = "w1/p6"

func newRespondEnv(t *testing.T, rounds int) *respondEnv {
	t.Helper()
	e := &respondEnv{reviewEnv: newReviewEnv(t, rex.Idle)}
	e.stage.Rounds = &rounds
	e.rx.Edit(func(s *rextest.State) {
		s.Agent(rex.Agent{Kind: "claude", Name: "r-7", Workspace: "w1", Tab: "w1/t6", Pane: responderPane, Status: rex.Working})
	})
	e.rec.Respond = func(_ context.Context, r dispatch.StageRun) (dispatch.Started, error) {
		e.responses = append(e.responses, r)
		return dispatch.Started{Pane: responderPane, Model: "m2", Harness: "box", Session: "s2", Account: "a"}, nil
	}
	return e
}

// reviewed writes the recommendations of the reviewer just dispatched, on feat, and refreshes.
func (e *respondEnv) reviewed(items ...publish.Recommendation) ([]Applied, []Skipped) {
	e.t.Helper()
	e.reviewerWrites(recommendations(e.t, []string{e.head("feat")}, items...))
	return e.v.run(e.rec)
}

// answers is the responder's report, on the same change, answering each item asked with did.
func (e *respondEnv) answers(did publish.Answer, asked ...int) {
	e.t.Helper()
	rep := publish.Report{State: publish.ReportInReview, Summary: "answered",
		Changes: []publish.Change{{Bookmark: "feat", Title: "feat: a", Body: "Adds a."}}}
	for _, n := range asked {
		rep.Responses = append(rep.Responses, publish.Response{Item: n, Answer: did, Reason: "because " + strconv.Itoa(n)})
	}
	b, err := json.Marshal(rep)
	if err != nil {
		e.t.Fatal(err)
	}
	e.write(filepath.Join(e.ws, publish.ReportFile), string(b))
}

func advise(text string) publish.Recommendation {
	return publish.Recommendation{Class: publish.Advice, File: "a.txt", Line: 1, Text: text}
}

func applied1(t *testing.T, applied []Applied, skipped []Skipped, publishes string) {
	t.Helper()
	if len(applied) != 1 || applied[0].Publish != publishes {
		t.Fatalf("want %s: applied %+v\nskipped %+v", publishes, applied, skipped)
	}
}

// With a cap of 2 and a reviewer that always has something new, the run gets two reviews and one
// response, and is published. The second review is final: its advice is counted, not kept.
// Between the two it runs as a worker does.
func TestRespondLoop(t *testing.T) {
	t.Parallel()
	e := newRespondEnv(t, 2)
	e.reviewing()
	implementerModel := e.v.get("r-7").Harness

	a, s := e.reviewed(advise("zebra"))
	applied1(t, a, s, PublishRespond)
	r := e.v.get("r-7")
	if r.State != note.InProgress || r.Phase != record.PhaseWorking || r.Stage != record.StageRespond || r.ReviewRound != 1 ||
		r.Pane != responderPane || !r.Unattended || r.Model != "m2" || r.Session != "s2" || r.Account != "a" || !r.AgentRunning() {
		t.Fatalf("record %+v", r)
	}
	if len(e.responses) != 1 || e.originHas("feat") != "" {
		t.Fatalf("%d responses, pushed %q", len(e.responses), e.originHas("feat"))
	}
	got := e.responses[0]
	if got.WS != e.ws || got.Pane != reviewerPane || got.Previous.Harness != implementerModel || got.Tier != r.Tier {
		t.Errorf("stage run %+v", got)
	}
	// The recommendations are a file, never the prompt's.
	if !strings.Contains(string(got.Files[publish.AskedFile]), `"text": "zebra"`) || strings.Contains(got.Prompt, "zebra") ||
		!strings.Contains(got.Prompt, publish.AskedFile) || !strings.Contains(got.Prompt, "Please add a.") {
		t.Errorf("files %s\nprompt:\n%s", got.Files[publish.AskedFile], got.Prompt)
	}

	// The implementer's report, still in the checkout, is not the responder's.
	if a, s = e.v.run(e.rec); len(a) != 0 || e.v.get("r-7").State != note.InProgress {
		t.Fatalf("applied %+v\nskipped %+v", a, s)
	}

	e.answers(publish.AnswerDeclined, 1)
	a, s = e.v.run(e.rec)
	applied1(t, a, s, PublishReview)
	if r := e.v.get("r-7"); r.Phase != record.PhaseReview || r.Stage != record.StageReview || r.ReviewRound != 2 ||
		r.Recommendations[0].Answer != publish.AnswerDeclined {
		t.Fatalf("record %+v", r)
	}
	// The response changed no commit: the earlier review's file is not the new one's.
	if e.dispatched() != 2 {
		t.Fatalf("%d reviews", e.dispatched())
	}

	// The final review is told what it is for, and given the answers as a file.
	first, last := e.reviews[0], e.reviews[1]
	if first.Answered != nil || strings.Contains(first.Prompt, "last review") {
		t.Errorf("the first review is final: %s\n%s", first.Answered, first.Prompt)
	}
	if !strings.Contains(last.Prompt, "This is the last review of this run") || !strings.Contains(last.Prompt, "give no advice") ||
		!strings.Contains(last.Prompt, dispatch.AnsweredFile) || strings.Contains(last.Prompt, "zebra") || strings.Contains(last.Prompt, "because 1") ||
		!strings.Contains(string(last.Answered), `"text": "zebra"`) || !strings.Contains(string(last.Answered), `"reason": "because 1"`) {
		t.Errorf("answered %s\nprompt:\n%s", last.Answered, last.Prompt)
	}

	a, s = e.reviewed(advise("second"), advise("third"), advise("fourth"))
	applied1(t, a, s, PublishDone)
	r = e.v.get("r-7")
	if r.State != note.InReview || r.ReviewRound != 2 || r.Stage != record.StagePublish || len(r.Recommendations) != 1 || r.AdviceNotKept != 3 ||
		e.dispatched() != 2 || len(e.responses) != 1 {
		t.Fatalf("%d reviews, %d responses, record %+v", e.dispatched(), len(e.responses), r)
	}
	e.bodyHas("- **advice** `a.txt:1` (round 1): zebra\n  - declined: because 1\n", "\nfinal review: 3 advice not kept\n")
	if body := e.gh.prs[0].body; strings.Contains(body, "- open") || strings.Contains(body, "second") {
		t.Errorf("the final review's advice is listed:\n%s", body)
	}
}

// A second review after one that recommended nothing follows no response, so it is not final: its
// advice is kept. It takes a publish that failed and a new report since.
func TestRespondSecondReviewWithNoResponse(t *testing.T) {
	t.Parallel()
	e := newRespondEnv(t, 2)
	e.reviewing()
	gh := e.rec.as("o/r").GH
	setGH(&e.rec, func(ctx context.Context, args ...string) ([]byte, error) {
		if slices.ContainsFunc(args, func(a string) bool { return strings.Contains(a, "/pulls") }) {
			return nil, errors.New("GitHub is down")
		}
		return gh(ctx, args...)
	})
	e.reviewed()
	if r := e.v.get("r-7"); r.Phase != record.PhaseAwaiting || r.ReviewRound != 1 {
		t.Fatalf("record %+v", r)
	}
	setGH(&e.rec, gh)
	e.again()
	if rv := e.reviews[1]; rv.Answered != nil || strings.Contains(rv.Prompt, "last review") {
		t.Errorf("the review is final:\n%s", rv.Prompt)
	}
	a, s := e.reviewed(advise("zebra"))
	applied1(t, a, s, PublishDone)
	if r := e.v.get("r-7"); r.ReviewRound != 2 || len(r.Recommendations) != 1 || r.AdviceNotKept != 0 {
		t.Errorf("record %+v", r)
	}
	e.bodyHas("- **advice** `a.txt:1` (round 2): zebra\n  - open\n")
}

// With a cap of 1 nothing responds: advice is published, a blocking item refuses the run.
func TestRespondCapOne(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		item    publish.Recommendation
		publish string
	}{{advise("first"), PublishDone}, {blocking, PublishRefused}} {
		t.Run(c.publish, func(t *testing.T) {
			t.Parallel()
			e := newRespondEnv(t, 1)
			e.reviewing()
			a, s := e.reviewed(c.item)
			applied1(t, a, s, c.publish)
			if r := e.v.get("r-7"); len(e.responses) != 0 || r.ReviewRound != 1 || len(r.Recommendations) != 1 || r.AdviceNotKept != 0 {
				t.Errorf("%d responses, record %+v", len(e.responses), r)
			}
			if c.publish == PublishDone {
				e.bodyHas("- **advice** `a.txt:1` (round 1): first\n  - open\n")
			}
		})
	}
}

// A second review that repeats an answered item, or has none, ends the loop before the cap. A
// blocking one that is still there refuses the run.
func TestRespondLoopEnds(t *testing.T) {
	t.Parallel()
	moved := advise("first")
	moved.Line = 30
	for _, c := range []struct {
		name          string
		first, second []publish.Recommendation
		publish       string
	}{
		{"repeated", []publish.Recommendation{advise("first")}, []publish.Recommendation{moved}, PublishDone},
		{"nothing", []publish.Recommendation{blocking}, nil, PublishDone},
		{"blocking repeated", []publish.Recommendation{blocking}, []publish.Recommendation{blocking}, PublishRefused},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			e := newRespondEnv(t, 3)
			e.reviewing()
			a, s := e.reviewed(c.first...)
			applied1(t, a, s, PublishRespond)
			e.answers(publish.AnswerDone, 1)
			e.v.run(e.rec)
			a, s = e.reviewed(c.second...)
			applied1(t, a, s, c.publish)
			if len(e.responses) != 1 || e.dispatched() != 2 {
				t.Errorf("%d reviews, %d responses", e.dispatched(), len(e.responses))
			}
		})
	}
}

// A blocking item open after the last review leaves the record refused, and --force publishes it
// with what was said of each.
func TestRespondBlockingAtCap(t *testing.T) {
	t.Parallel()
	e := newRespondEnv(t, 2)
	e.reviewing()
	e.reviewed(blocking)
	e.answers(publish.AnswerDone, 1)
	e.v.run(e.rec)
	other := blocking
	other.Text = "still reads it"
	a, s := e.reviewed(advise("left out"), other)
	applied1(t, a, s, PublishRefused)
	if r := e.v.get("r-7"); r.State != note.Waiting || r.Phase != record.PhaseRefused || r.Gate != publish.GateReview ||
		len(r.Recommendations) != 2 || r.Recommendations[1].Round != 2 || r.Recommendations[1].Class != publish.Blocking || r.AdviceNotKept != 1 {
		t.Fatalf("record %+v", r)
	}
	if e.originHas("feat") != "" || len(e.responses) != 1 {
		t.Errorf("pushed %q, %d responses", e.originHas("feat"), len(e.responses))
	}
	// Read again, the file gives the same record.
	if _, err := e.v.publish(e.rec, false); err != nil {
		t.Fatal(err)
	}
	if r := e.v.get("r-7"); len(r.Recommendations) != 2 || r.AdviceNotKept != 1 {
		t.Fatalf("published again by hand: %+v", r)
	}
	e.force()
	for _, want := range []string{"(round 1): reads ~/.ssh\n  - done: because 1\n", "(round 2): still reads it\n  - open\n", "\nfinal review: 1 advice not kept\n"} {
		if !strings.Contains(e.gh.prs[0].body, want) {
			t.Errorf("the body lacks %q:\n%s", want, e.gh.prs[0].body)
		}
	}
}

// A report that declines a blocking item, or leaves one unanswered, is refused as a report fault.
func TestRespondReportRefused(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		why   string
		did   publish.Answer
		asked []int
	}{
		{"may not be declined", publish.AnswerDeclined, []int{1}},
		{"item 1 has no response", publish.AnswerDone, nil},
	} {
		t.Run(c.why, func(t *testing.T) {
			t.Parallel()
			e := newRespondEnv(t, 2)
			e.reviewing()
			e.reviewed(blocking)
			e.answers(c.did, c.asked...)
			// The responder stops, leaving it.
			e.rx.Edit(func(s *rextest.State) {
				for _, sess := range s.Sessions {
					for i := range sess.Blocks {
						sess.Blocks[i].Status = rex.Idle
					}
				}
			})
			a, s := e.v.run(e.rec)
			r := e.v.get("r-7")
			if r.State != note.Waiting || r.Phase != record.PhaseRefusedReport || !strings.Contains(r.Summary, c.why) {
				t.Fatalf("record %+v\napplied %+v\nskipped %+v", r, a, s)
			}
			if e.dispatched() != 1 {
				t.Errorf("%d reviews", e.dispatched())
			}
		})
	}
}

// A response that cannot be dispatched leaves the run waiting on it, and a later refresh tries
// again.
func TestRespondDispatchFailureIsRetried(t *testing.T) {
	t.Parallel()
	e := newRespondEnv(t, 2)
	respond := e.rec.Respond
	e.rec.Respond = nil
	e.reviewing()
	if _, s := e.reviewed(advise("first")); !slices.ContainsFunc(s, func(s Skipped) bool { return strings.Contains(s.Reason, "no agent can be dispatched to respond") }) {
		t.Fatalf("skipped %+v", s)
	}
	// The reviewer is done and no responder started: the run holds no slot.
	if r := e.v.get("r-7"); r.Phase != record.PhaseAwaiting || r.AgentRunning() || r.Stage != record.StageReview || e.originHas("feat") != "" {
		t.Fatalf("record %+v", r)
	}
	e.rec.Respond = respond
	a, s := e.v.run(e.rec)
	applied1(t, a, s, PublishRespond)
	if _, err := os.Stat(filepath.Join(e.ws, publish.ReportFile)); err != nil {
		t.Errorf("the earlier report is gone: %v", err)
	}
}

// A reviewer still running after it wrote its file postpones the response, and keeps its slot.
func TestRespondWaitsForARunningReviewer(t *testing.T) {
	t.Parallel()
	e := newRespondEnv(t, 2)
	e.reviewing()
	e.rec.Respond = func(context.Context, dispatch.StageRun) (dispatch.Started, error) {
		return dispatch.Started{}, fmt.Errorf("the agent before is still running: %w", &dispatch.Kept{Pane: reviewerPane, Status: rex.Working})
	}
	e.reviewed(advise("first"))
	if r := e.v.get("r-7"); r.Phase != record.PhaseReview || !r.AgentRunning() {
		t.Fatalf("record %+v", r)
	}
}

// Between two stages no agent of the run is at work, so it counts against no cap.
func TestRespondBetweenStagesRunsNoAgent(t *testing.T) {
	t.Parallel()
	e := newRespondEnv(t, 2)
	review := e.rec.Review
	e.reviewing()
	e.reviewed(advise("zebra"))
	e.answers(publish.AnswerDone, 1)
	e.rec.Review = nil // the second review cannot start yet
	e.v.run(e.rec)
	if r := e.v.get("r-7"); r.Phase != record.PhaseAwaiting || r.Stage != record.StageRespond || r.AgentRunning() ||
		r.Recommendations[0].Answer != publish.AnswerDone {
		t.Fatalf("record %+v", r)
	}
	// Its report is read again, and the review starts.
	e.rec.Review = review
	a, s := e.v.run(e.rec)
	applied1(t, a, s, PublishReview)
	if r := e.v.get("r-7"); r.ReviewRound != 2 || !r.AgentRunning() {
		t.Errorf("record %+v", r)
	}
}

// Across implement, review and respond, each implementer's follow-ups are filed once, deduplicated
// by repository and title; the responder's prompt tells it earlier follow-ups are already filed
// without quoting the earlier report.
func TestRespondFollowups(t *testing.T) {
	t.Parallel()
	e := newRespondEnv(t, 2)
	e.rec.Filer = e.trk
	e.commit("main", "feat", map[string]string{"a.txt": "a\n"})
	e.reportOf(publish.Report{
		State:     publish.ReportInReview,
		Summary:   "done",
		Changes:   []publish.Change{{Bookmark: "feat", Title: "feat: a", Body: "Adds a."}},
		Followups: []publish.ReportFollowup{{Title: "first found", Body: "secret first detail"}},
	})
	a, s := e.v.run(e.rec)
	applied1(t, a, s, PublishReview)
	if got := e.trk.Filed(); len(got) != 1 || got[0].Title != "first found" {
		t.Fatalf("after implement, filed %+v", got)
	}

	a, s = e.reviewed(advise("zebra"))
	applied1(t, a, s, PublishRespond)
	prompt := e.responses[0].Prompt
	for _, want := range []string{"already filed", "`followups`", "newly found"} {
		if !strings.Contains(prompt, want) {
			t.Errorf("responder prompt lacks %q:\n%s", want, prompt)
		}
	}
	for _, forbid := range []string{"first found", "secret first detail"} {
		if strings.Contains(prompt, forbid) {
			t.Errorf("responder prompt quotes earlier report (%q):\n%s", forbid, prompt)
		}
	}

	// The responder repeats the earlier follow-up (same repo and title) and adds a new one.
	e.reportOf(publish.Report{
		State:     publish.ReportInReview,
		Summary:   "answered",
		Changes:   []publish.Change{{Bookmark: "feat", Title: "feat: a", Body: "Adds a."}},
		Responses: []publish.Response{{Item: 1, Answer: publish.AnswerDone, Reason: "fixed"}},
		Followups: []publish.ReportFollowup{
			{Title: "first found", Body: "repeated with different wording"},
			{Title: "second found", Body: "new detail"},
		},
	})
	a, s = e.v.run(e.rec)
	applied1(t, a, s, PublishReview)

	a, s = e.reviewed()
	applied1(t, a, s, PublishDone)

	got := e.trk.Filed()
	if len(got) != 2 || got[0].Project != "o/r" || got[0].Title != "first found" || got[1].Project != "o/r" || got[1].Title != "second found" {
		t.Fatalf("filed %+v", got)
	}
	r := e.v.get("r-7")
	if len(r.Followups) != 2 || r.Followups[0].URL != got[0].URL || r.Followups[1].URL != got[1].URL ||
		r.Followups[0].Pending || r.Followups[1].Pending {
		t.Errorf("record followups %+v", r.Followups)
	}
	for _, want := range []string{"## Follow-ups", got[0].URL, got[1].URL} {
		if !strings.Contains(e.gh.prs[0].body, want) {
			t.Errorf("PR body lacks %q:\n%s", want, e.gh.prs[0].body)
		}
	}
}

// again is the change's worker, claimed again, committing on top of it and reporting, which
// starts a new review.
func (e *respondEnv) again() {
	e.t.Helper()
	e.commit("feat", "feat", map[string]string{"b.txt": "b\n"})
	e.report(publish.Change{Bookmark: "feat", Title: "feat: a", Body: "Adds a, again."})
	a, s := e.v.run(e.rec)
	applied1(e.t, a, s, PublishReview)
}

func (e *respondEnv) bodyHas(wants ...string) {
	e.t.Helper()
	for _, want := range wants {
		if !strings.Contains(e.gh.prs[0].body, want) {
			e.t.Errorf("the body lacks %q:\n%s", want, e.gh.prs[0].body)
		}
	}
}

// A published run unblocked and published again still lists what its first run was recommended.
// The new loop is its own: it has all its rounds, and an item the first run answered is asked
// again, as item 1.
func TestRespondHistorySurvivesAnUnblock(t *testing.T) {
	t.Parallel()
	const old = "- **advice** `a.txt:1` (earlier run, round 1): zebra\n  - done: because 1\n"
	for _, repeated := range []bool{false, true} {
		t.Run(strconv.FormatBool(repeated), func(t *testing.T) {
			t.Parallel()
			e := newRespondEnv(t, 2)
			e.reviewing()
			e.reviewed(advise("zebra"))
			e.answers(publish.AnswerDone, 1)
			e.v.run(e.rec)
			a, s := e.reviewed()
			applied1(t, a, s, PublishDone)

			e.rerun()
			e.again()
			if r := e.v.get("r-7"); r.ReviewRound != 1 || len(r.Recommendations) != 0 || len(r.Earlier) != 1 {
				t.Fatalf("record %+v", r)
			}
			if !repeated {
				a, s = e.reviewed()
				applied1(t, a, s, PublishDone)
				e.bodyHas("Adds a, again.", old)
				return
			}
			a, s = e.reviewed(advise("zebra"))
			applied1(t, a, s, PublishRespond)
			e.answers(publish.AnswerDeclined, 1)
			a, s = e.v.run(e.rec)
			applied1(t, a, s, PublishReview)
			a, s = e.reviewed()
			applied1(t, a, s, PublishDone)
			e.bodyHas(old + "- **advice** `a.txt:1` (round 1): zebra\n  - declined: because 1\n")
		})
	}
}

// A run refused before its first publish, then dispatched again, shows in its first PR what the
// review that refused it said.
func TestRespondHistoryOfARefusedRun(t *testing.T) {
	t.Parallel()
	e := newRespondEnv(t, 1)
	e.reviewing()
	a, s := e.reviewed(blocking)
	applied1(t, a, s, PublishRefused)
	e.rerun()
	e.again()
	a, s = e.reviewed()
	applied1(t, a, s, PublishDone)
	e.bodyHas("- **blocking** `a.txt:1` (earlier run, round 1): reads ~/.ssh\n  - open\n")
}

// The file the last review left is not the new loop's first review, though the run dispatched
// again reports the same commits: a new reviewer reads them, and the body lists the item once.
func TestRespondHistoryOfUnchangedCommits(t *testing.T) {
	t.Parallel()
	e := newRespondEnv(t, 1)
	e.reviewing()
	e.reviewed(blocking)
	e.rerun()
	e.report(publish.Change{Bookmark: "feat", Title: "feat: a", Body: "Adds a, again."})
	a, s := e.v.run(e.rec)
	applied1(t, a, s, PublishReview)
	if r := e.v.get("r-7"); e.dispatched() != 2 || r.ReviewRound != 1 || len(r.Recommendations) != 0 {
		t.Fatalf("%d reviews, record %+v", e.dispatched(), r)
	}
	a, s = e.reviewed()
	applied1(t, a, s, PublishDone)
	if n := strings.Count(e.gh.prs[0].body, "reads ~/.ssh"); n != 1 {
		t.Errorf("listed %d times:\n%s", n, e.gh.prs[0].body)
	}
}

// A response, or a rework, whose environment is not prepared for the project waits: the run is not
// failed, the developer is warned with the command, the result has the project and the environment, and
// the refresh after it is prepared goes on.
func TestStageWaitsForItsEnvironment(t *testing.T) {
	t.Parallel()
	const command = "run `worklog environment prepare box o/r`"
	want := environment.NotReadyError{Environment: "box", Repo: "o/r", Lacks: "no template ready"}
	refusal := fmt.Errorf("r-7: not dispatched: %w", &want)
	waits := func(t *testing.T, v *vault, d Deps) {
		t.Helper()
		s, err := v.settleRead(t.Context(), d, []*record.Record{v.get("r-7")})
		if err != nil {
			t.Fatal(err)
		}
		if len(s.skipped) != 1 || !strings.Contains(s.skipped[0].Reason, command) ||
			len(s.warnings) != 1 || !strings.Contains(s.warnings[0], "r-7: waits: ") || !strings.Contains(s.warnings[0], command) {
			t.Errorf("skipped %+v, warnings %q", s.skipped, s.warnings)
		}
		if len(s.waits) != 1 || s.waits[0] != want || len(s.started) != 0 {
			t.Errorf("waits %+v, want %+v; started %q", s.waits, want, s.started)
		}
		if r := v.get("r-7"); r.State != note.InProgress || r.Phase != record.PhaseAwaiting || r.Gate != "" || r.AgentRunning() {
			t.Errorf("record %+v", r)
		}
	}
	t.Run("response", func(t *testing.T) {
		t.Parallel()
		e := newRespondEnv(t, 2)
		respond := e.rec.Respond
		e.rec.Respond = func(context.Context, dispatch.StageRun) (dispatch.Started, error) {
			return dispatch.Started{}, refusal
		}
		e.reviewing()
		e.reviewerWrites(recommendations(t, []string{e.head("feat")}, advise("first")))
		waits(t, e.v, e.rec)
		waits(t, e.v, e.rec)
		e.rec.Respond = respond
		s := e.v.settle(e.rec)
		applied1(t, s.applied, s.skipped, PublishRespond)
		if len(s.waits) != 0 || !slices.Equal(s.started, []string{"r-7"}) {
			t.Errorf("once prepared, waits %+v, started %q", s.waits, s.started)
		}
	})
	t.Run("rework", func(t *testing.T) {
		t.Parallel()
		e := newReworkEnv(t)
		e.fail = refusal
		e.reportIn(e.first, "first\n", publish.Report{})
		waits(t, e.v, e.rec)
		waits(t, e.v, e.rec)
		e.fail = nil
		s := e.v.settle(e.rec)
		applied1(t, s.applied, s.skipped, PublishRework)
		if !slices.Equal(s.started, []string{"r-7"}) {
			t.Errorf("started %q", s.started)
		}
	})
}
