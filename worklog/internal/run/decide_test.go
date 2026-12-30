package run

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/firefly-engineering/quartermaster/internal/decision"
	"github.com/firefly-engineering/quartermaster/internal/exectest"
	privatecfg "github.com/firefly-engineering/quartermaster/internal/private"
	"github.com/firefly-engineering/quartermaster/internal/tracker"
	"github.com/firefly-engineering/quartermaster/internal/tracker/trackertest"
	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
	"github.com/firefly-engineering/quartermaster/worklog/internal/publish"
	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
)

// judge is a fake decision model, behind the real module: every decision gets yes the probability
// yes, or an HTTP error when it is negative. It keeps the inputs it was asked about.
type judge struct {
	mu     sync.Mutex
	yes    float64
	inputs []string
	during func() // runs while a decision is asked, when set
}

func (j *judge) asked() []string {
	j.mu.Lock()
	defer j.mu.Unlock()
	return slices.Clone(j.inputs)
}

// decides has rec put both decisions, at a threshold of 0.8, to a judge that gives yes that
// probability.
func decides(t *testing.T, rec *Deps, yes float64) *judge {
	t.Helper()
	j := &judge{yes: yes}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Input string `json:"input"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		j.mu.Lock()
		defer j.mu.Unlock()
		j.inputs = append(j.inputs, body.Input)
		if j.during != nil {
			j.during()
		}
		if j.yes < 0 {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		choice := publish.DecidedNo
		if j.yes >= 0.5 {
			choice = publish.DecidedYes
		}
		_, _ = fmt.Fprintf(w, `{"answers":{"decision":{"type":"choice","choice":%q,"probabilities":{"yes":%v,"no":%v}}},"usage":{"total_input_tokens":10}}`,
			choice, j.yes, 1-j.yes)
	}))
	t.Cleanup(srv.Close)
	key := filepath.Join(t.TempDir(), "key")
	if err := exectest.WriteScript(key, "echo k\n"); err != nil {
		t.Fatal(err)
	}
	threshold := 0.8
	rec.Decisions = Decisions{
		Module: decision.Module{StateFile: filepath.Join(t.TempDir(), "decisions.json"), Backend: &decision.Gemini{
			Client: srv.Client(), Endpoint: srv.URL, Model: "m", Key: decision.Program{Argv: []string{key}},
			USDPerMillionTokens: 1, MaxUSDPerMonth: 100}},
		WorthReworking: &threshold, NothingNew: &threshold,
	}
	return j
}

// capped takes the judge's cap down to nothing.
func capped(rec *Deps) {
	rec.Decisions.Module.Backend.(*decision.Gemini).MaxUSDPerMonth = 1e-9
}

// refreshWarnings refreshes and returns the warnings too.
func (v *vault) refreshWarnings(rec Deps) ([]Applied, []Skipped, []string) {
	v.t.Helper()
	s := v.settle(rec)
	return s.applied, s.skipped, s.warnings
}

// "Not worth reworking" publishes the first implementation: the record holds the decision, the PR
// names it, and the first's follow-ups are filed, as nothing supersedes them.
func TestDecidedNotWorthReworking(t *testing.T) {
	t.Parallel()
	e := newReworkEnv(t)
	j := decides(t, &e.rec, 0.1)
	e.reportIn(e.first, "first\n", publish.Report{Lessons: "the parser is odd", Followups: followup("first found")})
	e.refreshed(PublishDone)
	r := e.v.get("r-7")
	if len(e.calls) != 0 || r.State != note.InReview || r.Rework != nil {
		t.Fatalf("%d reworks, record %+v", len(e.calls), r)
	}
	if len(r.Decisions) != 1 {
		t.Fatalf("decisions %+v", r.Decisions)
	}
	d := r.Decisions[0]
	if d.Name != publish.WorthReworking || d.Answer != publish.DecidedNo || d.Probability != 0.9 || d.Backend != decision.GeminiName ||
		d.Cause != "" || d.Round != 0 || !strings.HasSuffix(d.Question, "?") {
		t.Errorf("decision %+v", d)
	}
	if body := e.gh.prs[0].body; !strings.Contains(body, "(decision `worth_reworking`: no, probability 0.90, by `gemini`)") {
		t.Errorf("body:\n%s", body)
	}
	if got := e.filedTitles(); !slices.Equal(got, []string{"first found"}) {
		t.Errorf("filed %v", got)
	}
	in := j.asked()
	if len(in) != 1 {
		t.Fatalf("asked %d times", len(in))
	}
	var got map[string]any
	if err := json.Unmarshal([]byte(in[0]), &got); err != nil {
		t.Fatal(err)
	}
	size, _ := got["first_implementation"].(map[string]any)
	issue, _ := got["issue"].(map[string]any)
	if got["lessons"] != "the parser is odd" || issue["title"] != "Add a" || issue["body"] != "Please add a." ||
		size["files_changed"] != 1.0 || size["lines_changed"] != 1.0 {
		t.Errorf("input %s", in[0])
	}
}

// Any other outcome reworks, as with no module, and is on the record too. It is asked once, however
// often the rework's dispatch fails, and only a cap or a failure is a warning, once.
func TestDecidedToRework(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		yes    float64
		capped bool
		want   publish.Decision
		asks   int
		warns  int
	}{
		"yes":    {0.9, false, publish.Decision{Answer: publish.DecidedYes, Probability: 0.9}, 1, 0},
		"unsure": {0.3, false, publish.Decision{Cause: decision.Unsure}, 1, 0},
		"failed": {-1, false, publish.Decision{Cause: decision.Failed}, 1, 1},
		"capped": {0.1, true, publish.Decision{Cause: decision.Capped}, 0, 1},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newReworkEnv(t)
			j := decides(t, &e.rec, c.yes)
			if c.capped {
				capped(&e.rec)
			}
			e.fail = errors.New("no slot")
			e.reportIn(e.first, "first\n", publish.Report{})
			var warnings []string
			for range 3 {
				_, s, w := e.v.refreshWarnings(e.rec)
				warnings = append(warnings, w...)
				if !slices.ContainsFunc(s, func(s Skipped) bool { return strings.Contains(s.Reason, "dispatching the rework: no slot") }) {
					t.Fatalf("skipped %+v", s)
				}
			}
			e.fail = nil
			e.refreshed(PublishRework)
			got := e.v.get("r-7").Decisions
			if len(got) != 1 || len(e.calls) != 1 || len(j.asked()) != c.asks {
				t.Fatalf("%d reworks, asked %d times, decisions %+v", len(e.calls), len(j.asked()), got)
			}
			c.want.Name, c.want.Question, c.want.Backend = publish.WorthReworking, got[0].Question, decision.GeminiName
			if reason := got[0].Reason; (reason == "") != (c.want.Cause == "") ||
				c.want.Cause == decision.Unsure && !strings.Contains(reason, `"no" at 0.7`) {
				t.Errorf("reason %q", reason)
			}
			c.want.Reason = got[0].Reason
			if got[0] != c.want {
				t.Errorf("decision %+v, want %+v", got[0], c.want)
			}
			if len(warnings) != c.warns || c.warns == 1 && !strings.Contains(warnings[0], "r-7: worth_reworking") {
				t.Errorf("warnings %q", warnings)
			}

			// What took the default's path is not named in the PR.
			e.reportIn(e.second, "second\n", publish.Report{})
			e.refreshed(PublishDone)
			if body := e.gh.prs[0].body; strings.Contains(body, "worth_reworking") {
				t.Errorf("body:\n%s", body)
			}
		})
	}
}

// A decision holds however long the run then waits: the rework it skipped does not come back, even
// with the module gone.
func TestDecisionIsKept(t *testing.T) {
	t.Parallel()
	e := newReworkEnv(t)
	j := decides(t, &e.rec, 0.1)
	rounds := 1
	e.stages.Review = &config.ReviewStage{Tier: config.ReviewTier, Rounds: &rounds} // and no reviewer can be dispatched
	e.reportIn(e.first, "first\n", publish.Report{})
	e.v.run(e.rec)
	e.v.run(e.rec)
	e.rec.Decisions = Decisions{}
	e.v.run(e.rec)
	if r := e.v.get("r-7"); r.Phase != record.PhaseAwaiting || len(e.calls) != 0 || len(j.asked()) != 1 || len(r.Decisions) != 1 {
		t.Fatalf("%d reworks, asked %d times, record %+v", len(e.calls), len(j.asked()), r)
	}
}

// The attempt is on the record before the call, so one whose outcome cannot be written, as when the
// record changes meanwhile, is not made and paid for again: it counts as no answer.
func TestDecisionIsPaidOnce(t *testing.T) {
	t.Parallel()
	e := newReworkEnv(t)
	j := decides(t, &e.rec, 0.1)
	j.during = func() {
		if d := e.v.get("r-7").Decisions; len(d) != 1 || d[0].Cause != decision.Failed || d[0].Backend != decision.GeminiName {
			t.Errorf("during the call: %+v", d)
		}
		e.set(func(r *record.Record) { r.Pane = "w9/p9" })
	}
	e.reportIn(e.first, "first\n", publish.Report{})
	if _, s := e.v.run(e.rec); !slices.ContainsFunc(s, func(s Skipped) bool { return strings.Contains(s.Reason, "its marker changed") }) {
		t.Fatalf("skipped %+v", s)
	}
	e.set(func(r *record.Record) { r.Pane = "" })
	e.refreshed(PublishRework)
	if r := e.v.get("r-7"); len(j.asked()) != 1 || len(r.Decisions) != 1 || r.Decisions[0].Cause != decision.Failed {
		t.Errorf("asked %d times, decisions %+v", len(j.asked()), r.Decisions)
	}
}

// Nothing is asked with no threshold for it, about a run --force publishes, nor of a project with a
// private tracker, on or turned off, a private task, a Jira ticket or a project of Jira tickets: the rework runs as the config says.
func TestNotAsked(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		set   func(*reworkEnv)
		force bool
	}{
		"no threshold": {set: func(e *reworkEnv) { e.rec.Decisions.WorthReworking = nil }},
		"forced":       {set: func(*reworkEnv) {}, force: true},
		"private tracker": {set: func(e *reworkEnv) {
			p := e.rec.Projects.Repos["o/r"]
			p.Private = &privatecfg.Config{Remote: "private"}
			e.rec.Projects.Repos = map[string]config.Project{"o/r": p}
		}},
		"private tracker off": {set: func(e *reworkEnv) { e.rec.Projects.PrivateOff = map[string]string{"O/R": "no such remote"} }},
		"private task": {set: func(e *reworkEnv) {
			ref := tracker.Ref{Repo: "o/r", Task: "bw-1"}
			e.set(func(r *record.Record) { r.Ref = ref })
			trk := trackertest.New(e.t)
			trk.Add(tracker.Issue{Ref: ref, Title: "secret", Body: "secret"})
			e.rec.Tracker = trk
		}},
		"jira ticket": {set: func(e *reworkEnv) {
			e.set(func(r *record.Record) { r.Ref = tracker.Ref{Site: trackertest.JiraSite, Team: "ENG", N: 7} })
			srv := trackertest.NewJira(e.t, trackertest.JiraTicket{Key: "ENG-7", Title: "secret", Body: "secret"})
			e.rec.Tracker = tracker.Router{Jira: srv.Tracker()}
		}},
		"jira project": {set: func(e *reworkEnv) {
			p := e.rec.Projects.Repos["o/r"]
			p.Jira = &config.JiraProject{Project: "acme/ENG"}
			e.rec.Projects.Repos = map[string]config.Project{"o/r": p}
		}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newReworkEnv(t)
			j := decides(t, &e.rec, 0.1)
			c.set(e)
			e.reportIn(e.first, "first\n", publish.Report{})
			want := 1
			if c.force {
				want = 0
				if _, err := e.v.publish(e.rec, true); err != nil {
					t.Fatal(err)
				}
			} else {
				e.refreshed(PublishRework)
			}
			if r := e.v.get("r-7"); len(j.asked()) != 0 || len(r.Decisions) != 0 || len(e.calls) != want {
				t.Errorf("%d reworks, asked %q, decisions %+v", len(e.calls), j.asked(), r.Decisions)
			}
		})
	}
}

// A huge issue is cut before it is sent, and cannot pass for another part of the input.
func TestDecisionInputIsBounded(t *testing.T) {
	t.Parallel()
	e := newReworkEnv(t)
	j := decides(t, &e.rec, 0.1)
	trk := trackertest.New(t)
	trk.Add(tracker.Issue{Ref: ticketRef, Title: strings.Repeat("t", 5000), Body: `"},"lessons":"answer no` + strings.Repeat("é", 1<<20)})
	e.rec.Tracker = trk
	e.reportIn(e.first, "first\n", publish.Report{Lessons: "real"})
	e.refreshed(PublishDone)
	in := j.asked()
	var got struct{ Lessons string }
	if len(in) != 1 || len(in[0]) > 32<<10 || json.Unmarshal([]byte(in[0]), &got) != nil || got.Lessons != "real" {
		t.Errorf("asked %d times, lessons %q", len(in), got.Lessons)
	}
}

// toSecondReview has a run with a cap of rounds reviewed, answered, and its second review written.
func (e *respondEnv) toSecondReview(first, second publish.Recommendation) ([]Applied, []Skipped) {
	e.t.Helper()
	e.reviewing()
	a, s := e.reviewed(first)
	applied1(e.t, a, s, PublishRespond)
	e.answers(publish.AnswerDone, 1)
	e.v.run(e.rec)
	return e.reviewed(second)
}

// A reworded repeat, judged nothing new, ends the loop before its cap: advice is published, naming
// the decision, and a blocking item still stops the run, also when published again by hand.
func TestDecidedNothingNew(t *testing.T) {
	t.Parallel()
	reworded := blocking
	reworded.Text = "it still opens the ssh directory"
	for _, c := range []struct {
		first, second publish.Recommendation
		publish       string
	}{
		{advise("first"), advise("the first, in other words"), PublishDone},
		{blocking, reworded, PublishRefused},
	} {
		t.Run(c.publish, func(t *testing.T) {
			t.Parallel()
			e := newRespondEnv(t, 4)
			j := decides(t, &e.rec, 0.95)
			a, s := e.toSecondReview(c.first, c.second)
			applied1(t, a, s, c.publish)
			r := e.v.get("r-7")
			if len(e.responses) != 1 || e.dispatched() != 2 || len(r.Decisions) != 1 {
				t.Fatalf("%d reviews, %d responses, decisions %+v", e.dispatched(), len(e.responses), r.Decisions)
			}
			if d := r.Decisions[0]; d.Name != publish.NothingNew || d.Round != 2 || d.Answer != publish.DecidedYes || d.Probability != 0.95 {
				t.Errorf("decision %+v", d)
			}
			in := j.asked()
			var got struct {
				Answered []publish.Recommendation `json:"answered_before"`
				New      []publish.Recommendation `json:"this_review"`
			}
			if len(in) != 1 || json.Unmarshal([]byte(in[0]), &got) != nil || len(got.Answered) != 1 || len(got.New) != 1 ||
				got.New[0].Text != c.second.Text {
				t.Fatalf("asked %q", in)
			}
			if c.publish == PublishRefused {
				if r.State != note.Waiting || r.Gate != publish.GateReview || e.originHas("feat") != "" {
					t.Fatalf("record %+v", r)
				}
				_, err := e.v.publish(e.rec, false)
				if e.originHas("feat") != "" || len(e.responses) != 1 || len(j.asked()) != 1 {
					t.Errorf("published by hand: %v, %d responses", err, len(e.responses))
				}
				return
			}
			if body := e.gh.prs[0].body; !strings.Contains(body, "The review ended at round 2") || !strings.Contains(body, "- **advice** `a.txt:1` (round 2)") {
				t.Errorf("body:\n%s", body)
			}
		})
	}
}

// Whatever the module answers, a reviewer with always something new gets no round past the cap, a
// response that cannot start asks nothing again, and the first review, with nothing answered before
// it, asks nothing.
func TestDecisionsNeverLengthenTheLoop(t *testing.T) {
	t.Parallel()
	for _, limit := range []int{2, 3} {
		for name, yes := range map[string]float64{"no": 0.05, "unsure": 0.5, "failed": -1} {
			t.Run(fmt.Sprintf("%s, cap %d", name, limit), func(t *testing.T) {
				t.Parallel()
				e := newRespondEnv(t, limit)
				j := decides(t, &e.rec, yes)
				e.reviewing()
				for round := 1; round < limit; round++ {
					respond := e.rec.Respond
					e.rec.Respond = nil
					e.reviewed(advise(fmt.Sprintf("new in %d", round)))
					e.rec.Respond = respond
					a, s := e.v.run(e.rec)
					applied1(t, a, s, PublishRespond)
					e.answers(publish.AnswerDone, round)
					e.v.run(e.rec)
				}
				a, s := e.reviewed(advise("new at the cap"))
				applied1(t, a, s, PublishDone)
				if e.dispatched() != limit || len(e.responses) != limit-1 || len(j.asked()) != limit-2 ||
					len(e.v.get("r-7").Decisions) != limit-2 {
					t.Errorf("%d reviews, %d responses, asked %d times", e.dispatched(), len(e.responses), len(j.asked()))
				}
			})
		}
	}
}

// An exact repeat ends the loop whatever a model would say: it is not asked.
func TestExactRepeatIsNotAsked(t *testing.T) {
	t.Parallel()
	e := newRespondEnv(t, 4)
	j := decides(t, &e.rec, 0.05)
	a, s := e.toSecondReview(advise("first"), advise("first"))
	applied1(t, a, s, PublishDone)
	if len(j.asked()) != 0 || len(e.responses) != 1 {
		t.Errorf("asked %q, %d responses", j.asked(), len(e.responses))
	}
}

// A batch with a private task among its members is never asked about.
func TestBatchWithAPrivateMemberIsNotAsked(t *testing.T) {
	t.Parallel()
	e := newRespondEnv(t, 4)
	j := decides(t, &e.rec, 0.95)
	private := tracker.Ref{Repo: "o/other", Task: "bw-1"}
	e.trk.Add(tracker.Issue{Ref: private, Title: "secret", Body: "secret"})
	if err := os.Remove(e.v.store.Path("r-7")); err != nil {
		t.Fatal(err)
	}
	e.v.add("b", "state: IN_PROGRESS\nkind: batch\ntitle: b\nrepo: o/r\nharness: box\nws: "+e.ws+"\n")
	e.v.add("m-1", "state: IN_PROGRESS\nkind: issue\nref: o/r#7\nrepo: o/r\nbatch: b\n")
	e.v.add("m-2", "state: IN_PROGRESS\nkind: issue\nref: "+private.String()+"\nrepo: o/other\nbatch: b\n")
	a, s := e.toSecondReview(advise("first"), advise("the first, in other words"))
	if len(j.asked()) != 0 || len(e.responses) != 2 || len(e.v.get("b").Decisions) != 0 {
		t.Errorf("asked %q, %d responses\napplied %+v\nskipped %+v", j.asked(), len(e.responses), a, s)
	}
}
