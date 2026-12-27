package publish

import (
	"slices"
	"strings"
	"testing"

	"github.com/firefly-engineering/quartermaster/internal/vocab"
	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/runlog"
)

// changed is a run's one change on trunk, with no review.
func changed() Facts {
	return Facts{Trunk: "main", Fork: "0", Heads: []Head{{Bookmark: "a", Commit: "1", OnBelow: true, Ahead: true}},
		Commits: []string{"1"}, Paths: []runlog.ChangedPath{{Path: "x.go"}}, Lines: 4}
}

// readBy is changed, reviewed with recs.
func readBy(recs ...Recommendation) Facts {
	f := changed()
	f.Recommendations = &Recommendations{Items: recs, Commits: []string{"1"}}
	return f
}

func facts(edit func(*Facts)) Facts {
	f := changed()
	edit(&f)
	return f
}

// staged is a project's stages: a rework, and rounds reviews, 0 for no review stage.
func staged(rework bool, rounds int) config.Stages {
	var s config.Stages
	if rework {
		s.Rework = &config.ReworkStage{}
	}
	if rounds > 0 {
		s.Review = &config.ReviewStage{Rounds: &rounds}
	}
	return s
}

// Every row of the table of spec §9.2, in its order, and what each rule leaves out.
func TestNext(t *testing.T) {
	t.Parallel()
	denied := facts(func(f *Facts) { f.Paths = []runlog.ChangedPath{{Path: ".github/workflows/ci.yml"}} })
	missing := facts(func(f *Facts) { f.Heads[0].Commit = "" })
	taken := facts(func(f *Facts) { f.Taken = []string{"a"} })
	large := facts(func(f *Facts) { f.Lines = 41 })
	gates := config.Publish{Deny: config.PublishDenyFloor, MaxLines: 40, ConflictRounds: new(2)}
	conflicted := func(f Facts) Facts { f.Conflicts = []Conflict{{Commit: "1", Files: []string{"x.go"}}}; return f }
	first := Run{Stages: staged(true, 2), AtWork: true}
	with := func(r Run, edit func(*Run)) Run { edit(&r); return r }
	decided := func(name, answer string) func(*Run) {
		return func(r *Run) { r.Decided = map[string]string{name: answer} }
	}
	// reviewed is a run whose reviewer of round reads it, after rounds before it that were answered.
	reviewed := func(rounds, round int, before ...ReviewItem) Run {
		return Run{Stages: staged(true, rounds), AtWork: true, Progress: runlog.Progress{
			Stage: vocab.StageReview, Phase: vocab.PhaseReview, Round: round, Recommendations: before}}
	}
	unstaged := func(r *Run) { r.Stages = config.Stages{} }
	answered := ReviewItem{Round: 1, Recommendation: advise, Answer: AnswerDone}
	other := Recommendation{Class: Advice, File: "b.go", Line: 2, Text: "shorten"}

	for _, c := range []struct {
		name  string
		run   Run
		facts Facts
		want  Step // Refusal, Forced and Read are told by the fields below
		gate  string
		force []string // the gates forced
		read  int      // the items kept of the round read
		lost  int      // its advice not kept
	}{
		// rework
		{name: "a first report is reworked, unless a model says not to", run: first, facts: changed(),
			want: Step{Do: DoRework, Stage: vocab.StageRework, Ask: WorthReworking}},
		{name: "worth reworking", run: with(first, decided(WorthReworking, DecidedYes)), facts: changed(), want: Step{Do: DoRework, Stage: vocab.StageRework}},
		{name: "no answer reworks", run: with(first, decided(WorthReworking, "")), facts: changed(), want: Step{Do: DoRework, Stage: vocab.StageRework}},
		{name: "a denied path is reworked", run: with(first, decided(WorthReworking, "")), facts: denied, want: Step{Do: DoRework, Stage: vocab.StageRework}},
		{name: "too large a change is reworked", run: with(first, decided(WorthReworking, "")), facts: large, want: Step{Do: DoRework, Stage: vocab.StageRework}},
		{name: "not worth reworking is reviewed", run: with(first, decided(WorthReworking, DecidedNo)), facts: changed(),
			want: Step{Do: DoReview, Stage: vocab.StageReview, Round: 1, Followups: true}},
		{name: "a rework is reviewed, never reworked", facts: changed(),
			run: with(first, func(r *Run) {
				r.Stage, r.Spare, r.Rework = vocab.StageRework, true, &Rework{Outcome: ReworkAdopted}
			}),
			want: Step{Do: DoReview, Stage: vocab.StageReview, Round: 1}},
		{name: "a first implementation gone back to is not reworked again", facts: changed(),
			run: with(first, func(r *Run) {
				r.Stage, r.Rework = vocab.StageImplement, &Rework{Outcome: ReworkRefused}
			}),
			want: Step{Do: DoReview, Stage: vocab.StageReview, Round: 1, Followups: true}},
		{name: "a run published before is not reworked", facts: taken, run: with(first, func(r *Run) { r.Branches = []string{"a"} }),
			want: Step{Do: DoReview, Stage: vocab.StageReview, Round: 1, Followups: true}},
		{name: "a batch is not reworked", facts: changed(), run: with(first, func(r *Run) { r.Batch = true }),
			want: Step{Do: DoReview, Stage: vocab.StageReview, Round: 1, Followups: true}},
		{name: "a refused run is not reworked", facts: changed(), run: with(first, func(r *Run) { r.AtWork = false }),
			want: Step{Do: DoReview, Stage: vocab.StageReview, Round: 1, Followups: true}},
		{name: "opted out of every stage", facts: changed(), run: with(first, func(r *Run) { r.OptedOut = true }),
			want: Step{Do: DoPublish, Stage: vocab.StagePublish, Followups: true}},

		// refuse, at another gate
		{name: "a missing bookmark is not reworked", run: first, facts: missing, gate: GateBookmarks,
			want: Step{Do: DoRefuse, Stage: vocab.StagePublish, Followups: true}},
		{name: "a taken branch is not reworked, its review still to come", run: first, facts: taken, gate: GateBranch,
			want: Step{Do: DoRefuse, Followups: true}},
		{name: "a denied path, its review still to come", run: Run{Stages: staged(false, 2), AtWork: true}, facts: denied, gate: GateDeny,
			want: Step{Do: DoRefuse, Followups: true}},
		{name: "a denied path, with no review", run: Run{AtWork: true}, facts: denied, gate: GateDeny,
			want: Step{Do: DoRefuse, Stage: vocab.StagePublish, Followups: true}},

		{name: "too large a change", run: Run{AtWork: true}, facts: large, gate: GateSize,
			want: Step{Do: DoRefuse, Stage: vocab.StagePublish, Followups: true}},

		// respond
		{name: "advice under the cap is answered", run: reviewed(2, 1), facts: readBy(advise), read: 1,
			want: Step{Do: DoRespond, Stage: vocab.StageRespond, Round: 1}},
		{name: "blocking under the cap is answered", run: reviewed(2, 1), facts: readBy(block), read: 1,
			want: Step{Do: DoRespond, Stage: vocab.StageRespond, Round: 1}},
		{name: "something new is answered, unless a model says it is not", run: reviewed(3, 2, answered), facts: readBy(other), read: 1,
			want: Step{Do: DoRespond, Stage: vocab.StageRespond, Round: 2, Ask: NothingNew}},
		{name: "no answer responds", run: with(reviewed(3, 2, answered), decided(NothingNew, "")), facts: readBy(other), read: 1,
			want: Step{Do: DoRespond, Stage: vocab.StageRespond, Round: 2}},
		{name: "a model cannot end the loop at a first review", run: with(reviewed(2, 1), decided(NothingNew, DecidedYes)), facts: readBy(advise), read: 1,
			want: Step{Do: DoRespond, Stage: vocab.StageRespond, Round: 1}},
		{name: "a refused run is given no responder", run: with(reviewed(2, 1), func(r *Run) { r.AtWork = false }), facts: readBy(block), read: 1, gate: GateReview,
			want: Step{Do: DoRefuse, Stage: vocab.StageReview}},

		// wait, review
		{name: "a reviewer at work is waited for", run: reviewed(2, 1), facts: changed(), want: Step{Do: DoWait, Stage: vocab.StageReview}},
		{name: "a response is reviewed, for the last time", facts: changed(),
			run: with(reviewed(2, 1, answered), func(r *Run) {
				r.Stage, r.Phase = vocab.StageRespond, vocab.PhaseAwaiting
			}),
			want: Step{Do: DoReview, Stage: vocab.StageReview, Round: 2, Final: true}},

		// refuse, at the review
		{name: "a blocking item at the cap refuses", run: reviewed(2, 2, answered), facts: readBy(block, other), read: 1, lost: 1, gate: GateReview,
			want: Step{Do: DoRefuse, Stage: vocab.StageReview}},
		{name: "a repeated blocking item refuses", facts: readBy(block), read: 1, gate: GateReview,
			run:  reviewed(3, 2, ReviewItem{Round: 1, Recommendation: block, Answer: AnswerDone}),
			want: Step{Do: DoRefuse, Stage: vocab.StageReview}},
		{name: "a faulty file refuses", run: reviewed(2, 1), gate: GateReview,
			facts: facts(func(f *Facts) { f.ReviewFault, f.ReviewerStopped = "do not decode", "idle" }),
			want:  Step{Do: DoRefuse, Stage: vocab.StageReview}},
		{name: "a stopped reviewer refuses", run: reviewed(2, 1), facts: facts(func(f *Facts) { f.ReviewerStopped = "idle" }), gate: GateReview,
			want: Step{Do: DoRefuse, Stage: vocab.StageReview, ReviewerStopped: "idle"}},

		// refuse, for a review owed when the project lost the stage
		{name: "at its review, the stage gone", run: with(reviewed(2, 1), unstaged), facts: changed(), gate: GateReview,
			want: Step{Do: DoRefuse}},
		{name: "refused by its review, the stage gone", facts: changed(), gate: GateReview,
			run: with(reviewed(2, 1, ReviewItem{Round: 1, Recommendation: block}), func(r *Run) {
				unstaged(r)
				r.Phase, r.AtWork = vocab.PhaseRefused, false
			}),
			want: Step{Do: DoRefuse}},
		{name: "answered, the stage gone", facts: changed(), gate: GateReview,
			run: with(reviewed(2, 1, answered), func(r *Run) {
				unstaged(r)
				r.Stage, r.Phase = vocab.StageRespond, vocab.PhaseAwaiting
			}),
			want: Step{Do: DoRefuse}},
		{name: "another gate leaves the review owed", run: with(reviewed(2, 1), unstaged), facts: large, gate: GateSize,
			want: Step{Do: DoRefuse}},
		{name: "forced past the review it owes", force: []string{GateSize, GateReview}, facts: large,
			run:  with(reviewed(2, 1), func(r *Run) { unstaged(r); r.Force = true }),
			want: Step{Do: DoPublish, Stage: vocab.StagePublish}},

		// publish
		{name: "no stage", run: Run{AtWork: true}, facts: changed(), want: Step{Do: DoPublish, Stage: vocab.StagePublish, Followups: true}},
		{name: "nothing recommended", run: reviewed(2, 1), facts: readBy(), want: Step{Do: DoPublish, Stage: vocab.StagePublish}},
		{name: "only repeats", run: reviewed(3, 2, answered), facts: readBy(advise), read: 1, want: Step{Do: DoPublish, Stage: vocab.StagePublish}},
		{name: "a model ends the loop", run: with(reviewed(3, 2, answered), decided(NothingNew, DecidedYes)), facts: readBy(other), read: 1,
			want: Step{Do: DoPublish, Stage: vocab.StagePublish}},
		{name: "a final review's advice is left out", run: reviewed(2, 2, answered), facts: readBy(other), lost: 1,
			want: Step{Do: DoPublish, Stage: vocab.StagePublish}},
		{name: "a cap of 1 gives no response, and keeps advice", run: reviewed(1, 1), facts: readBy(advise), read: 1,
			want: Step{Do: DoPublish, Stage: vocab.StagePublish}},
		{name: "a cap of 1 refuses a blocking item", run: reviewed(1, 1), facts: readBy(block), read: 1, gate: GateReview,
			want: Step{Do: DoRefuse, Stage: vocab.StageReview}},

		// send back
		{name: "a conflict goes back before a review", run: Run{Stages: staged(false, 2), AtWork: true}, facts: conflicted(changed()),
			want: Step{Do: DoSendBack, Followups: true}},
		{name: "a conflict goes back before the publish", run: Run{AtWork: true, Progress: runlog.Progress{ConflictRound: 1}}, facts: conflicted(changed()),
			want: Step{Do: DoSendBack, Followups: true}},
		{name: "a conflict found after the review goes back", run: reviewed(2, 1), facts: conflicted(readBy()), want: Step{Do: DoSendBack}},
		{name: "a conflict waits for the reviewer at work", run: reviewed(2, 1), facts: conflicted(changed()), want: Step{Do: DoWait, Stage: vocab.StageReview}},
		{name: "a review is answered before a conflict", run: reviewed(2, 1), facts: conflicted(readBy(block)), read: 1,
			want: Step{Do: DoRespond, Stage: vocab.StageRespond, Round: 1}},
		{name: "a rework comes before a conflict", run: with(first, decided(WorthReworking, "")), facts: conflicted(changed()),
			want: Step{Do: DoRework, Stage: vocab.StageRework}},
		{name: "one sent back is not reworked", run: with(first, func(r *Run) { r.ConflictRound = 1 }), facts: changed(),
			want: Step{Do: DoReview, Stage: vocab.StageReview, Round: 1, Followups: true}},
		{name: "a conflict at the cap is published", run: Run{AtWork: true, Progress: runlog.Progress{ConflictRound: 2}}, facts: conflicted(changed()),
			want: Step{Do: DoPublish, Stage: vocab.StagePublish, Followups: true}},
		{name: "forced, a conflict is published", run: Run{AtWork: true, Force: true}, facts: conflicted(changed()),
			want: Step{Do: DoPublish, Stage: vocab.StagePublish, Followups: true}},
		{name: "a refused run tried again goes back", run: Run{}, facts: conflicted(changed()), want: Step{Do: DoSendBack, Followups: true}},
		{name: "another gate refuses before a conflict", run: Run{AtWork: true}, facts: conflicted(large), gate: GateSize,
			want: Step{Do: DoRefuse, Stage: vocab.StagePublish, Followups: true}},
		{name: "a published run is never sent back", run: Run{AtWork: true, Progress: runlog.Progress{Branches: []string{"a"}}}, facts: conflicted(taken),
			want: Step{Do: DoPublish, Stage: vocab.StagePublish, Followups: true}},

		// force
		{name: "forced, a first report is not reworked nor reviewed", run: with(first, func(r *Run) { r.Force = true }), facts: denied,
			want: Step{Do: DoPublish, Stage: vocab.StagePublish, Followups: true}, force: []string{GateDeny, GateReview}},
		{name: "forced, too large a change is published", run: Run{Force: true}, facts: large,
			want: Step{Do: DoPublish, Stage: vocab.StagePublish, Followups: true}, force: []string{GateSize}},
		{name: "forced, a review is not answered", run: with(reviewed(2, 1), func(r *Run) { r.Force = true }), facts: readBy(block), read: 1,
			want: Step{Do: DoPublish, Stage: vocab.StagePublish}, force: []string{GateReview}},
		{name: "forced, a missing bookmark refuses", run: with(first, func(r *Run) { r.Force = true }), facts: missing, gate: GateBookmarks,
			want: Step{Do: DoRefuse, Stage: vocab.StagePublish, Followups: true}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			got := Next(c.run, c.facts, gates)
			gate := ""
			if got.Refusal != nil {
				gate = got.Refusal.Gate
			}
			var forced []string
			for _, r := range got.Forced {
				forced = append(forced, r.Gate)
			}
			if gate != c.gate || !slices.Equal(forced, c.force) {
				t.Errorf("refused at %q, forced %v, want %q, %v", gate, forced, c.gate, c.force)
			}
			if (got.Read != nil) != (c.facts.Recommendations != nil) {
				t.Fatalf("read %+v", got.Read)
			}
			if r := got.Read; r != nil {
				kept := slices.DeleteFunc(slices.Clone(r.Items), func(i ReviewItem) bool { return i.Round != r.Round })
				if r.Round != c.run.Round || len(kept) != c.read || r.NotKept != c.lost || len(r.Items) != len(kept)+len(c.run.Recommendations) {
					t.Errorf("read %+v, want %d kept and %d not of round %d", r, c.read, c.lost, c.run.Round)
				}
			}
			got.Refusal, got.Forced, got.Read = nil, nil, nil
			if got.Do != c.want.Do || got.Ask != c.want.Ask || got.Stage != c.want.Stage || got.Round != c.want.Round ||
				got.Final != c.want.Final || got.ReviewerStopped != c.want.ReviewerStopped || got.Followups != c.want.Followups {
				t.Errorf("got  %+v\nwant %+v", got, c.want)
			}
		})
	}
}

// walk takes a run through its stages as the publisher does, every reviewer recommending something
// new and every implementer reporting, until it is published or refused.
func walk(t *testing.T, run Run, rec func(round int) Recommendation) []string {
	t.Helper()
	var steps []string
	read := changed()
	for range 20 {
		step := Next(run, read, config.Publish{})
		run.Decided = map[string]string{step.Ask: ""}
		if step.Ask != "" {
			step = Next(run, read, config.Publish{})
		}
		steps = append(steps, string(step.Do))
		run.Stage, run.Phase, read, run.Decided = step.Stage, vocab.PhaseAwaiting, changed(), nil
		switch step.Do {
		case DoRework:
			run.Rework, run.Spare = &Rework{Outcome: ReworkAdopted}, true
		case DoReview:
			run.Phase, run.Round = vocab.PhaseReview, step.Round
			read = readBy(rec(step.Round))
		case DoRespond:
			run.Recommendations = slices.Clone(step.Read.Items)
			for i := range run.Recommendations {
				run.Recommendations[i].Answer = AnswerDone
			}
		default:
			return steps
		}
	}
	t.Fatalf("the run does not end: %v", steps)
	return nil
}

// However much its reviewers find, a run goes only forward, and ends.
func TestNextWalksTheStages(t *testing.T) {
	t.Parallel()
	advice := func(round int) Recommendation {
		return Recommendation{Class: Advice, File: "a.go", Line: 1, Text: strings.Repeat("x", round)}
	}
	blocking := func(round int) Recommendation {
		r := advice(round)
		r.Class = Blocking
		return r
	}
	for _, c := range []struct {
		name   string
		stages config.Stages
		rec    func(int) Recommendation
		force  bool
		want   string
	}{
		{"no stage", staged(false, 0), advice, false, "publish"},
		{"rework alone, once", staged(true, 0), advice, false, "rework publish"},
		{"a cap of 1", staged(false, 1), advice, false, "review publish"},
		{"a cap of 2", staged(false, 2), advice, false, "review respond review publish"},
		{"a cap of 2, blocked", staged(false, 2), blocking, false, "review respond review refuse"},
		{"a cap of 3, reworked", staged(true, 3), advice, false, "rework review respond review respond review publish"},
		{"forced", staged(true, 3), blocking, true, "publish"},
	} {
		if got := strings.Join(walk(t, Run{Stages: c.stages, AtWork: true, Force: c.force}, c.rec), " "); got != c.want {
			t.Errorf("%s: %s, want %s", c.name, got, c.want)
		}
	}
}

// Conflicts are only looked for when they would change the answer.
func TestConflictsMatter(t *testing.T) {
	t.Parallel()
	taken := facts(func(f *Facts) { f.Taken = []string{"a"} })
	reviewing := Run{Stages: staged(false, 1), AtWork: true, Progress: runlog.Progress{Stage: vocab.StageReview, Phase: vocab.PhaseReview, Round: 1}}
	for _, c := range []struct {
		name   string
		run    Run
		facts  Facts
		rounds int
		want   bool
	}{
		{"about to be published", Run{AtWork: true}, changed(), 1, true},
		{"about to be reviewed", Run{AtWork: true, Stages: staged(false, 1)}, changed(), 1, true},
		{"reviewed", reviewing, readBy(), 1, true},
		{"its reviewer at work", reviewing, changed(), 1, false},
		{"to be reworked", Run{AtWork: true, Stages: staged(true, 0)}, changed(), 1, false},
		{"at the cap", Run{AtWork: true, Progress: runlog.Progress{ConflictRound: 1}}, changed(), 1, false},
		{"none is sent back", Run{AtWork: true}, changed(), 0, false},
		{"forced", Run{AtWork: true, Force: true}, changed(), 1, false},
		{"published before", Run{AtWork: true, Progress: runlog.Progress{Branches: []string{"a"}}}, taken, 1, false},
	} {
		pub := config.Publish{ConflictRounds: &c.rounds}
		if got := c.run.ConflictsMatter(Next(c.run, c.facts, pub), c.facts, pub); got != c.want {
			t.Errorf("%s: %v", c.name, got)
		}
	}
}

// The label is only read when it changes something: a forced publish of a run with no review does
// not wait on a tracker.
func TestOptOutMatters(t *testing.T) {
	t.Parallel()
	taken := facts(func(f *Facts) { f.Taken = []string{"a"} })
	for _, c := range []struct {
		name  string
		run   Run
		facts Facts
		want  bool
	}{
		{"no stage", Run{AtWork: true}, changed(), false},
		{"a review", Run{Stages: staged(false, 1)}, changed(), true},
		{"a rework", Run{Stages: staged(true, 0), AtWork: true}, changed(), true},
		{"a rework whose branch is taken", Run{Stages: staged(true, 0), AtWork: true}, taken, false},
		{"a forced rework", Run{Stages: staged(true, 0), AtWork: true, Force: true}, changed(), false},
		{"reworked already", Run{Stages: staged(true, 0), AtWork: true, Progress: runlog.Progress{Spare: true}}, changed(), false},
	} {
		if got := c.run.OptOutMatters(c.facts); got != c.want {
			t.Errorf("%s: %v", c.name, got)
		}
	}
}

// What the record keeps of a refusal says what a force would pass besides its gate, a review that
// never was or that is owed included.
func TestRefusedSaysWhatElseIsPassed(t *testing.T) {
	t.Parallel()
	gates := config.Publish{Deny: []string{"ci/**"}, MaxLines: 40}
	block := Recommendation{Class: Blocking, File: "a.go", Line: 1, Text: "x"}
	in := func(f Facts, path string, lines int) Facts {
		f.Paths, f.Lines = []runlog.ChangedPath{{Path: path}}, lines
		return f
	}
	reviewing := Run{Stages: staged(false, 2), Progress: runlog.Progress{Stage: vocab.StageReview, Round: 1}}
	owes := reviewing
	owes.Stages = config.Stages{}
	stopped := owes
	stopped.Recommendations = []ReviewItem{{Round: 1, Recommendation: block}}
	optedOut := reviewing
	optedOut.OptedOut = true
	for name, c := range map[string]struct {
		run   Run
		facts Facts
		gate  string
		count int
		want  runlog.Also
	}{
		"nothing else":            {Run{}, in(changed(), "ci/a", 1), GateDeny, 1, runlog.Also{}},
		"too large, not reviewed": {reviewing, in(changed(), "ci/a", 41), GateDeny, 1, runlog.Also{Oversize: true, Unreviewed: true}},
		"opted out of a review":   {optedOut, in(changed(), "ci/a", 1), GateDeny, 1, runlog.Also{}},
		"reviewed, and it passed": {reviewing, in(readBy(), "a", 41), GateSize, 41, runlog.Also{}},
		"blocking items open":     {reviewing, in(readBy(block), "a", 41), GateSize, 41, runlog.Also{Blocking: true}},
		"the review gate itself":  {reviewing, readBy(block), GateReview, 1, runlog.Also{}},
		"owes a review":           {owes, in(changed(), "a", 41), GateSize, 41, runlog.Also{Unreviewed: true}},
		"owes a response":         {stopped, in(changed(), "a", 41), GateSize, 41, runlog.Also{Blocking: true}},
		"stopped by a response":   {stopped, changed(), GateReview, 1, runlog.Also{}},
	} {
		step := Next(c.run, c.facts, gates)
		if step.Refusal == nil || step.Refusal.Gate != c.gate {
			t.Errorf("%s: %+v", name, step)
			continue
		}
		if got := c.run.Refused(*step.Refusal, c.facts, gates); got.Also != c.want || got.Count != c.count {
			t.Errorf("%s: %+v, want %d, %+v", name, got, c.count, c.want)
		}
	}
}
