package run

import (
	"github.com/firefly-engineering/quartermaster/worklog/internal/dispatch"
	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
	"github.com/firefly-engineering/quartermaster/worklog/internal/publish"
	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
)

// The values of Applied.Publish.
const (
	PublishAwaiting = "awaiting"
	PublishReview   = "review"
	PublishRespond  = "respond"
	PublishRework   = "rework"
	PublishHeld     = "held"
	PublishDone     = "published"
	PublishRefused  = "refused"
)

// outcome is what a run proves of its record, filled in as the run is judged and published. A field
// left at its zero value leaves what the record has. [outcome.apply] is the one place that turns it
// into record fields.
type outcome struct {
	was *record.Record // the record judged, as read; what the writes check it still is

	to      note.State // the state it moves to, was's when it does not
	summary string     // its summary then
	// resume is the summary of a WAITING record moved back to IN_PROGRESS before it moves to to: a
	// run goes on from there.
	resume string
	phase  record.Phase
	stage  record.Stage

	report  string   // the hash of the report applied
	publish string   // what became of the publish: Applied.Publish
	pr      string   // the bottom PR
	pushed  []string // the branches pushed; set as each push succeeds, so a later failure still records them
	forced  []string // the gates passed by `--force`, in gate order; a publish with none clears the record's

	gate            string // the gate that refused
	reviewerStopped string // why the reviewer stopped, when the review gate refuses for that

	round int                  // the review round
	items []publish.ReviewItem // every round's recommendations
	// reviewer is the pane of the reviewer dispatched, and agent the one dispatched to respond to
	// the review or to rework the run: the record's worker from then.
	reviewer string
	agent    *dispatch.Started
	// rework is what became of the rework that reported. back returns the run to its first
	// implementation instead: the spare checkout becomes the run's again, with the report applied
	// there, and the rework as given.
	rework, back *publish.Rework
	followups    []record.Followup // those filed, or listed

	// For the caller, not the record.
	held     string // why the publish was held for the signing agent
	stale    bool   // the record changed while its run was published: nothing is to be written
	warnings []string
}

// newOutcome is an outcome that changes nothing of rec yet.
func newOutcome(rec *record.Record) *outcome { return &outcome{was: rec, to: rec.State} }

// moves has o move the record to state s with summary.
func (o *outcome) moves(s note.State, summary string) { o.to, o.summary = s, summary }

// resumed has o start from IN_PROGRESS, moving a WAITING record back there with why.
func (o *outcome) resumed(why string) { o.to, o.resume = note.InProgress, why }

// refusedReport has o move the record to WAITING on a report that failed a check; worker is what
// its worker did, as refusedSummary takes it.
func (o *outcome) refusedReport(reason, worker string) {
	o.phase = record.PhaseRefusedReport
	o.moves(note.Waiting, refusedSummary(reason, worker))
}

// takeReport applies rep: WAITING moves the record with the sanitised summary; IN_REVIEW only marks
// it awaiting publication (the publisher moves it, with its PR).
func (o *outcome) takeReport(rep publish.Report) {
	o.report, o.summary = rep.Hash, rep.Summary
	if rep.State == publish.ReportWaiting {
		o.phase, _ = record.AskedPhase(rep.Summary) // ParseReport checked it
		o.to = note.Waiting
		return
	}
	o.phase, o.publish = record.PhaseAwaiting, PublishAwaiting
}

// applied is what o reports once written.
func (o *outcome) applied() Applied {
	a := Applied{Item: o.was.ID, From: o.was.State.String(), To: o.to.String(), Summary: o.summary,
		PR: o.pr, Report: o.report, Publish: o.publish}
	if o.was.Ref != (note.Ref{}) {
		a.Ref = o.was.Ref.String()
	}
	if o.phase == record.PhasePublished {
		a.Branches, a.Forced = o.pushed, o.forced
	}
	for _, f := range o.followups {
		if f.URL != "" {
			a.Followups = append(a.Followups, f.URL)
		}
	}
	return a
}

// did lists what o did outside the vault: what [Applied.did] does, a publish that failed part way
// included, and the agent started, whose pane and checkout only the record would name.
func (o *outcome) did() []string {
	a := o.applied()
	a.Branches = o.pushed
	out := a.did()
	if o.reviewer != "" {
		out = append(out, "started a reviewer in pane "+o.reviewer)
	}
	if o.agent != nil {
		s := "started an agent in pane " + o.agent.Pane
		if o.agent.Workspace != "" {
			s += " in checkout " + o.agent.Workspace
		}
		out = append(out, s)
	}
	return out
}

// apply writes o in r, the record as it now is. date is the moves'.
func (o *outcome) apply(r *record.Record, date string) error {
	if o.pr != "" {
		r.PR = o.pr // before the moves, which keep the pr out of the links
	}
	if o.resume != "" {
		if err := r.Move(note.InProgress, o.resume, date); err != nil {
			return err
		}
	}
	if o.to != r.State {
		if err := r.Move(o.to, o.summary, date); err != nil {
			return err
		}
	} else if o.summary != "" {
		r.SetSummary(o.summary)
	}
	// After the moves, which end a phase.
	if o.phase != "" {
		r.Phase = o.phase
	}
	switch o.phase {
	case record.PhaseRefused:
		r.Gate, r.ReviewerStopped = o.gate, o.reviewerStopped
	case record.PhasePublished:
		r.Forced = o.forced
	}
	if o.stage != "" {
		r.Stage = o.stage
	}
	if o.report != "" {
		r.Report = o.report
	}
	r.Branches = mergeBranches(r.Branches, o.pushed)
	if o.round > 0 {
		r.ReviewRound = o.round
	}
	if o.items != nil {
		r.Recommendations = o.items
	}
	if o.rework != nil {
		r.Rework = o.rework
	}
	if o.reviewer != "" {
		r.SetPane(o.reviewer)
		r.Unattended = true
	}
	if a := o.agent; a != nil {
		r.SetPane(a.Pane)
		r.Model, r.Harness, r.Session, r.Account = a.Model, a.Harness, a.Session, a.Account
		r.Unattended = true
		if a.Workspace != "" {
			// A rework: the first's checkout is the spare, and the new one has no report yet.
			r.SpareWS, r.WS = r.WS, a.Workspace
			r.Rework, r.Report = &publish.Rework{Report: r.Report}, ""
		}
	}
	if o.back != nil {
		// The rework's session is not one to resume in the first's checkout.
		r.WS, r.SpareWS = r.SpareWS, r.WS
		r.Rework, r.Report = o.back, o.back.Report
		r.Session, r.Account = "", ""
	}
	r.Followups = mergeFollowups(r.Followups, o.followups)
	return nil
}
