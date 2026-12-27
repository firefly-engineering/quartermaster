package publish

import (
	"github.com/firefly-engineering/quartermaster/internal/vocab"
	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/runlog"
)

// What a run does next (spec §9.2, ADR 0029): Next holds the whole rule, over a run and the facts
// the publisher read, and the publisher only carries its answer out. Every loop is counted here: a
// run is reworked once, is reviewed at most as often as its stage's rounds, is answered after
// no review but one under that cap, and goes back to be rebased at most as often as `conflict_rounds`.

// Do is what the publisher does next with a run whose changes are reported ready.
type Do string

// What Next answers.
const (
	DoRework  Do = "rework"  // have a second implementer write it again
	DoReview  Do = "review"  // dispatch the reviewer of Step.Round
	DoWait    Do = "wait"    // the reviewer dispatched before is still at work
	DoRespond Do = "respond" // have an implementer answer the review of Step.Round
	DoRefuse  Do = "refuse"  // a gate's no, Step.Refusal
	DoPublish Do = "publish" // every gate passes, or was forced
	// DoSendBack has its worker rebase it onto trunk's head, where Facts.Conflicts are.
	DoSendBack Do = "send-back"
)

// Run is a run as Next judges it: what its record keeps, what its project and its issue say of the
// stages, and what is asked of it now.
type Run struct {
	runlog.Progress
	Stages config.Stages // the project's, with the review its record says it owes (config.Stages.OwingReview)
	// OptedOut is whether its issue opts out of every optional stage. It need only be known when
	// OptOutMatters.
	OptedOut bool
	// AtWork is whether its record is one an implementer may be started for: never a refused one.
	AtWork bool
	Force  bool // the developer forced the publish: no agent is started
	// Decided is the answer of each decision asked since (ADR 0030), by name, "" for no answer.
	Decided map[string]string
}

// WillRework reports whether the run is one to be reworked once its first report passes the gates,
// so that its implementer is asked for lessons and its follow-ups wait: its project has the stage,
// it is no batch and did not opt out, and it was not reworked, reviewed or published before, nor sent
// back for a conflict, which is looked for once the rework is behind it.
func (r Run) WillRework() bool {
	return r.Stages.Rework != nil && !r.OptedOut && !r.Batch && r.Rework == nil && !r.Spare && len(r.Branches) == 0 &&
		r.ConflictRound == 0 && r.implementing()
}

// Reviews reports whether the run has a review stage.
func (r Run) Reviews() bool { return r.Stages.Review != nil && !r.OptedOut }

// OptOutMatters reports whether OptedOut changes what the run, of the facts f, does next. A run to be
// reworked published nothing, so a branch of its that is taken refuses it whatever its issue says.
func (r Run) OptOutMatters(f Facts) bool {
	r.OptedOut = false
	return r.Reviews() || r.startsImplementer() && len(f.Taken) == 0 && r.WillRework()
}

// lostReview is why the run may not be published though it has no review stage any more, "" for any run
// that may: its record does not say it was claimed with one (`review_owed`), and it was at its review, or
// answering one, when its project lost the stage. So it is for a record from before the key, and for any
// run claimed with no review stage that got one from the configuration and lost it again. What that review
// found, or would have, still stops it (ADR 0029).
func (r Run) lostReview() string {
	if r.Stages.Review != nil {
		return ""
	}
	var owed string
	switch r.Stage {
	case vocab.StageRespond:
		owed = "the response to its review was not reviewed"
	case vocab.StageReview:
		owed = "its review was not finished, or not read yet"
		if r.openBlocking() > 0 {
			owed = "its review has open blocking recommendations"
		}
	default:
		return ""
	}
	return OwedReason + owed
}

// openBlocking counts the open blocking recommendations on the run's record.
func (r Run) openBlocking() (n int) {
	for _, i := range r.Recommendations {
		if i.OpenBlocking(r.Round) {
			n++
		}
	}
	return n
}

// blocked counts the open blocking recommendations that stop the run: those of the review f holds, or
// the record's when it lost its review stage.
func (r Run) blocked(f Facts) int {
	switch {
	case f.Reviewed():
		return len(f.Recommendations.Blocking())
	case r.Stage == vocab.StageReview && r.lostReview() != "":
		return r.openBlocking()
	}
	return 0
}

// also is what a force past gate, which refused f, would pass besides it. A review still to come
// counts, as does one the run owes. Nothing for a gate no force passes.
func (r Run) also(gate string, f Facts, pub config.Publish) (out runlog.Also) {
	if !runlog.Forceable(gate) {
		return out
	}
	_, passed := Check(f, Policy{Publish: pub, Published: r.Branches, Review: r.Reviews(), Force: true})
	if owed := r.lostReview(); owed != "" {
		passed = append(passed, Refusal{Gate: GateReview, Reason: owed})
	}
	for _, o := range passed {
		if o.Gate == gate {
			continue
		}
		switch o.Gate {
		case GateSize:
			out.Oversize = true
		case GateReview:
			out.Blocking = r.blocked(f) > 0
			out.Unreviewed = !out.Blocking
		}
	}
	return out
}

// goesBack reports whether a conflict of the run, of the facts f, with trunk's head sends it back: only
// before its first publish, as an open PR's branch is never rewritten by one, and under the cap. A
// refused run that is tried again does too: only a force opens its PR conflicted.
func (r Run) goesBack(f Facts, pub config.Publish) bool {
	return !r.Force && len(f.Taken) == 0 && r.ConflictRound < pub.MaxConflictRounds()
}

// ConflictsMatter reports whether f.Conflicts, not read yet, could change step, what Next says the run
// does by f and pub: it is about to be reviewed or published, and a conflict would send it back.
func (r Run) ConflictsMatter(step Step, f Facts, pub config.Publish) bool {
	return step.Ask == "" && (step.Do == DoReview || step.Do == DoPublish) && r.goesBack(f, pub)
}

func (r Run) startsImplementer() bool { return r.AtWork && !r.Force }

// implementing reports whether the run is at its first implementation.
func (r Run) implementing() bool { return r.Stage == "" || r.Stage == vocab.StageImplement }

// Step is what a run does next.
type Step struct {
	Do Do
	// Ask names the decision that may change this answer, one to put to the model before the step is
	// taken: Next is asked again with what it Decided. An answer can only skip the rework or end
	// the loop.
	Ask string
	// Stage is the run's once the step is taken, "" to leave it where it is.
	Stage vocab.Stage
	// Round is the review to dispatch, or to answer.
	Round int
	Final bool // the review to dispatch is the run's final one (FinalReview)
	// Refusal is the gate that refused, and ReviewerStopped why the reviewer stopped, when it
	// refused for that.
	Refusal         *Refusal
	ReviewerStopped string
	Forced          []Refusal // the gates passed by force
	// Read is the review read of these commits, nil for none.
	Read *ReadReview
	// Followups is whether the report's follow-ups held back are filed now: no rework supersedes it.
	Followups bool
}

// ReadReview is a review as the record keeps it.
type ReadReview struct {
	Round   int
	Items   []ReviewItem // every round's, this one's last
	NotKept int          // the advice of a final review that Items leaves out
}

// Next is what run does next, by f and the project's gates pub.
func Next(run Run, f Facts, pub config.Publish) Step {
	policy := Policy{Publish: pub, Published: run.Branches}
	// The rework comes first: a review reads what it leaves. It waits on the gates no force passes.
	if run.startsImplementer() && run.WillRework() {
		r, _ := Check(f, policy)
		worth, asked := run.Decided[WorthReworking]
		if (r == nil || runlog.Forceable(r.Gate)) && worth != DecidedNo {
			step := Step{Do: DoRework, Stage: vocab.StageRework}
			if !asked {
				step.Ask = WorthReworking
			}
			return step
		}
	}

	step := Step{Followups: run.implementing()}
	// Changes that are not whole are refused before any review is thought of. The review gate judges a
	// review that is over: one still to come is waited for, once the other gates pass, unless forced.
	reviews := run.Reviews() && f.Whole()
	awaits := reviews && !run.Force && f.awaitsReview()
	policy.Review, policy.Force = reviews && !awaits, run.Force
	refusal, forced := Check(f, policy)
	owed := run.lostReview()
	if owed != "" && refusal == nil {
		if r := (Refusal{Gate: GateReview, Reason: owed}); run.Force {
			forced = append(forced, r)
		} else {
			refusal = &r
		}
	}
	if reviews && f.Reviewed() {
		rounds := run.Stages.Review.MaxRounds()
		step.Read = readReview(run, f, rounds)
		// A response comes before a blocking item refuses the run, and before advice is published.
		// It follows only a review that is not the last, and that asks something the response before
		// did not answer.
		if run.startsImplementer() && (refusal == nil || refusal.Gate == GateReview) &&
			step.Read.Round < rounds && ResponseDue(step.Read.Items, step.Read.Round) {
			answer, asked := run.Decided[NothingNew]
			repeats := len(LastAnswered(step.Read.Items, step.Read.Round)) > 0 // a first review repeats nothing
			if !repeats || answer != DecidedYes {
				step.Do, step.Stage, step.Round = DoRespond, vocab.StageRespond, step.Read.Round
				if repeats && !asked {
					step.Ask = NothingNew
				}
				return step
			}
		}
	}
	switch {
	case refusal == nil && awaits && run.Phase == vocab.PhaseReview:
		step.Do, step.Stage = DoWait, vocab.StageReview
	case refusal == nil && len(f.Conflicts) > 0 && run.goesBack(f, pub):
		// Before a review, which would be of commits about to be rewritten. Its new run's claim says
		// the stage.
		step.Do = DoSendBack
	case refusal == nil && awaits:
		step.Stage = vocab.StageReview
		step.Do, step.Round = DoReview, run.Round+1
		step.Final = FinalReview(run.Recommendations, step.Round, run.Stages.Review.MaxRounds())
	case refusal == nil:
		step.Do, step.Stage, step.Forced = DoPublish, vocab.StagePublish, forced
	default:
		step.Do, step.Refusal = DoRefuse, refusal
		switch {
		case owed != "": // whatever gate refused: its stage is what says the review is owed
		case refusal.Gate == GateReview:
			step.Stage = vocab.StageReview
			if f.reviewerGaveNone() {
				step.ReviewerStopped = f.ReviewerStopped
			}
		case !reviews: // with a review still to come, the stage stays where it is
			step.Stage = vocab.StagePublish
		}
	}
	return step
}

// readReview is the review f holds, of run capped at rounds of them. Whatever its reviewer was told,
// a final one keeps its blocking items only. No response follows one, so what it leaves is never
// judged for "nothing new".
func readReview(run Run, f Facts, rounds int) *ReadReview {
	read := &ReadReview{Round: max(run.Round, 1)}
	recs := f.Recommendations.Items
	if FinalReview(run.Recommendations, read.Round, rounds) {
		recs = f.Recommendations.Blocking()
		read.NotKept = len(f.Recommendations.Items) - len(recs)
	}
	read.Items = SetRound(run.Recommendations, read.Round, recs)
	return read
}
