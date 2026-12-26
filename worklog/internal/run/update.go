package run

import (
	"context"
	"errors"
	"slices"

	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
	"github.com/firefly-engineering/quartermaster/worklog/internal/publish"
	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
)

// The values of an Update's Publish, what the reconciler reports of a publish.
const (
	PublishAwaiting = "awaiting"
	PublishReview   = "review"
	PublishRespond  = "respond"
	PublishRework   = "rework"
	PublishHeld     = "held"
	PublishDone     = "published"
	PublishRefused  = "refused"
)

// Update is what a run proves of its record: the move and the fields to write, with what was read
// of the record, which [Update.Check] and [Update.Begin] check again. The caller makes the move
// from From to To itself, between [Update.Begin] and [Update.Finish].
type Update struct {
	// From is the state the move starts from: IN_PROGRESS for a WAITING record moved back there
	// (resume set). To is the state it moves to, From when it does not move, and the zero State
	// when the publisher planned no state at all.
	From, To note.State
	Summary  string // the move's summary

	// What the update reports.
	PR       string   // the bottom PR published
	Report   string   // the hash of the report applied
	Publish  string   // awaiting, review, respond, rework, held, published or refused
	Branches []string // the branches pushed
	Forced   []string // the gates passed by force
	// Followups are those of the report applied (followup.go).
	Followups []record.Followup

	rep *reportApply  // a report applied; nil for none
	pub *publishApply // a publish's part; nil for none
	// phase is the record's after the update, "" to leave what the move leaves. A publish's
	// (pub) comes after it.
	phase record.Phase
	// read is the record's summary when read.
	read string
	// resume is the fallback summary for a WAITING record moved back to IN_PROGRESS (a refused
	// report, a worker that asked, stalled or exited, or a waiting run entering review): when
	// non-empty, Begin moves it back to IN_PROGRESS, which From already names, before the rest
	// applies.
	resume string
}

// newUpdate is an update of rec that changes nothing yet.
func newUpdate(rec *record.Record) Update {
	return Update{From: rec.State, read: rec.Summary}
}

// transition is u as a move to state s with summary.
func (u Update) transition(s note.State, summary string) Update {
	u.To, u.Summary = s, summary
	return u
}

// resumed is u starting from IN_PROGRESS after moving a WAITING record back there with why.
func (u Update) resumed(why string) Update {
	u.From, u.resume = note.InProgress, why
	return u
}

// refusedReport is u as the move to WAITING on a report that failed a check; worker is what
// its worker did, as RefusedSummary takes it.
func (u Update) refusedReport(reason, worker string) Update {
	u.phase = record.PhaseRefusedReport
	return u.transition(note.Waiting, RefusedSummary(reason, worker))
}

// Was is the state the record must still be in.
func (u *Update) Was() note.State {
	if u.resume != "" {
		return note.Waiting
	}
	return u.From
}

// Check reports whether r's report or phase changed since the update was planned.
func (u *Update) Check(r *record.Record) error {
	if u.rep != nil && r.Report != u.rep.was {
		return errors.New("its report changed since refresh read it")
	}
	if u.pub != nil && u.pub.back != nil && (r.Rework == nil || r.Rework.Outcome != "") {
		return errors.New("its rework changed since refresh read it")
	}
	if u.pub != nil && u.rep == nil {
		if r.Report != u.pub.report {
			return errors.New("its report changed since refresh read it")
		}
		if r.Phase != u.pub.was {
			return errors.New("its phase changed since refresh read it")
		}
	}
	return nil
}

// Begin makes in r what comes before the move: the PR, and the move back to IN_PROGRESS of a
// WAITING record. date is the move's.
func (u *Update) Begin(r *record.Record, date string) error {
	if u.pub != nil && u.pub.pr != "" {
		r.PR = u.pub.pr // before the moves, which keep the pr out of the links
	}
	if u.resume != "" {
		if r.Summary != u.read {
			return errors.New("its summary changed since refresh read it")
		}
		// The summary stands where the move brings none: it must not stay the old WAITING one.
		if err := r.Move(note.InProgress, u.resume, date); err != nil {
			return err
		}
	}
	if u.pub != nil && u.From == note.Waiting && u.To == note.InReview {
		// A refused run the developer published: unblocked, then in review.
		if err := r.Move(note.InProgress, u.Summary, date); err != nil {
			return err
		}
	}
	return nil
}

// Finish writes in r what comes after the move: the report's and the publish's fields.
func (u *Update) Finish(r *record.Record) {
	if u.phase != "" {
		r.Phase = u.phase
	}
	if u.rep != nil {
		r.Report = u.rep.hash
		if u.rep.items != nil {
			r.Recommendations = u.rep.items
		}
		if u.rep.rework != nil {
			r.Rework = u.rep.rework
		}
		if u.rep.awaiting && u.Summary != "" {
			r.SetSummary(u.Summary)
		}
	}
	if u.pub != nil {
		r.Phase, r.Gate, r.ReviewerStopped = u.pub.phase, u.pub.gate, u.pub.stopped
		if u.pub.stage != "" {
			r.Stage = u.pub.stage
		}
		if len(u.pub.branches) > 0 {
			r.Branches = mergeBranches(r.Branches, u.pub.branches)
		}
		if u.pub.pane != "" {
			r.SetPane(u.pub.pane)
			r.Unattended = true
		}
		if u.pub.round > 0 {
			r.ReviewRound = u.pub.round
		}
		if u.pub.items != nil {
			r.Recommendations = u.pub.items
		}
		if a := u.pub.agent; a != nil {
			r.SetPane(a.Pane)
			r.Model, r.Harness, r.Session, r.Account = a.Model, a.Harness, a.Session, a.Account
			r.Unattended = true
			if a.Workspace != "" {
				// A rework: the first's checkout is the spare, and the new one has no report yet.
				r.SpareWS, r.WS = r.WS, a.Workspace
				r.Rework, r.Report = &publish.Rework{Report: r.Report}, ""
			}
		}
		if u.pub.back != nil {
			r.WS, r.SpareWS = r.SpareWS, r.WS
			r.Rework, r.Report = u.pub.back, u.pub.back.Report
			r.Session, r.Account = "", ""
		}
		if u.pub.summary != "" {
			r.Summary = u.pub.summary
		}
		if u.pub.ok {
			r.Forced = u.pub.forced
		}
	}
	r.Followups = mergeFollowups(r.Followups, u.Followups)
}

// Ask says why a caller looks at a run. The zero value is the reconciler's.
type Ask struct {
	// Probe only reads which report a look would apply (Look.Report): no lock, nothing filed,
	// published or planned. It is `worklog reports`.
	Probe bool
	// Publish is the developer's `worklog publish`: a run the publisher refused is tried again.
	Publish bool
	Force   bool // past the deny, size and review gates
}

// Look is what looking at a record's run found.
type Look struct {
	// Record is the record as looked at, read under the lock: the one Update is of. Nil when it
	// was not read.
	Record *record.Record
	Report string  // for Ask.Probe: the hash of the report not applied yet; "" for none
	Update *Update // the change to apply; nil is none
	// Settled says the run settled the record: the caller checks nothing more of it.
	Settled bool
	// Skipped is why a publish did not happen, to report the record as skipped with; "" for a
	// publish that did, or none.
	Skipped string
	Held    string // why the publish was held for the signing agent; "" when not held
	// Reasons are why the run left the record as it was, when not Settled.
	Reasons []string
	Refused string // why the report failed its checks; "" when it did not
	// Awaiting says the run waits on the publisher: its worker's idling is no stall.
	Awaiting bool
	// Unpublished is why a publish was tried, or asked for, and did not happen; "" otherwise.
	Unpublished string
	Warnings    []string
}

// Look is the one way into a record's run: it reads its report, files its follow-ups and
// publishes its changes, as ask says, under hold (nil for a probe). A record with no run to look
// at is left alone. members are a batch's, whose refs its PRs may close too.
func (d Deps) Look(ctx context.Context, hold *Hold, rec *record.Record, members []*record.Record, ask Ask) (l Look) {
	if ask.Probe {
		if d.Has(rec) {
			if r := d.readNewReport(ctx, rec); r.reason == "" {
				l.Report = r.rep.Hash
			}
		}
		return l
	}
	if !d.asked(rec, ask) {
		return l
	}
	rec, err := hold.enter(ctx, d.Store, rec)
	if err != nil {
		why := "its run could not be looked at: " + err.Error()
		return Look{Settled: true, Skipped: why, Unpublished: why}
	}
	l.Record = rec
	switch {
	case !d.asked(rec, ask):
		return l
	case ask.Publish && d.Publish == nil:
		l.Unpublished = "publishing is not configured"
		return l
	}
	tool := "refresh"
	if ask.Publish {
		tool = "publish"
	}
	u := newUpdate(rec)
	// A refused run has no new report taken in: only the one applied is published again, below.
	retry := ask.Publish && rec.Phase == record.PhaseRefused
	r := reportRead{reason: "its publish was refused"}
	if !retry {
		r = d.readNewReport(ctx, rec)
	}
	settle := func(x Update) Look {
		l.Update, l.Settled = &x, true
		return l
	}
	// A rework whose report is refused falls back to the first implementation, once its agent
	// has stopped: until then it may be writing it.
	if reworking(rec) && r.refused && !r.unchecked {
		stopped := true
		if rec.Pane != "" {
			s, _ := d.Worker(ctx, rec.Pane, rec.WS)
			stopped = s.Summary != ""
		}
		if stopped {
			l.Refused = r.reason
			if ask.Publish {
				l.Unpublished = "the rework's report was refused: the next refresh publishes the first implementation"
			}
			return settle(fallBack(rec, r.reason))
		}
	}
	if reportWasRefused(rec) {
		// Whatever is planned now starts from IN_PROGRESS.
		switch {
		case r.reason == "":
			u = u.resumed("its report passes now")
		case r.refused && RefusedSummary(r.reason, idleIn(rec.Pane)) != rec.Summary:
			// The reason changed, or the worker that left it was gone, which only rex says. A rex
			// that fails, or a worker back at work, leaves the summary until a later refresh.
			var stopped Stopped
			if rec.Pane != "" {
				stopped, _ = d.Worker(ctx, rec.Pane, rec.WS)
				if stopped.Summary == "" {
					break
				}
			}
			if worker := stopped.refusedWorker(rec.Pane); RefusedSummary(r.reason, worker) != rec.Summary {
				return settle(u.resumed("its report passes now").refusedReport(r.reason, worker))
			}
		}
	} else if reportWaiting(rec) {
		switch {
		case r.reason == "":
			// A worker answered in its pane reports from IN_PROGRESS.
			u = u.resumed("report received")
		case r.refused && rec.Pane != "":
			// A worker that stopped on a bad report surfaces why, and reportWasRefused keeps reading it.
			if stopped, _ := d.Worker(ctx, rec.Pane, rec.WS); stopped.Summary != "" {
				return settle(u.resumed("report received").refusedReport(r.reason, stopped.refusedWorker(rec.Pane)))
			}
		}
	}
	if r.reason == "" {
		u = reportUpdate(u, rec, r.rep)
		if rec.Stage == record.StageRespond && r.rep.State == publish.ReportInReview {
			items, err := publish.ApplyResponses(rec.Recommendations, rec.ReviewRound, r.rep.Responses)
			if err == nil { // readReport checked them
				u.rep.items = items
				with := rec.Clone()
				with.Recommendations = items
				rec = with
			}
		}
		keeps := r.rep.KeepFirst != ""
		if reworking(rec) && r.rep.State == publish.ReportInReview && !keeps {
			u.rep.rework = &publish.Rework{Outcome: publish.ReworkAdopted, Report: rec.Rework.Report}
			with := rec.Clone()
			with.Rework = u.rep.rework
			rec = with
		}
		// A first implementation a rework may supersede has its follow-ups filed by the
		// publishing, once it knows.
		held := r.rep.State == publish.ReportInReview && !keeps && d.Publish != nil && d.mayRework(ctx, rec, members)
		if len(r.rep.Followups) > 0 && !held {
			u.Followups, l.Warnings = d.followUps(ctx, rec, r.rep)
			with := rec.Clone()
			with.Followups = mergeFollowups(rec.Followups, u.Followups)
			rec = with
		}
		if keeps {
			if ask.Publish {
				l.Unpublished = "the rework kept the first implementation: the next refresh publishes it"
			}
			return settle(switchBack(u, rec, publish.ReworkKept, r.rep.KeepFirst))
		}
		if r.rep.State == publish.ReportInReview && d.Publish != nil {
			var reason string
			u, reason = d.publishUpdate(ctx, u, rec, members, r.rep, tool, ask.Force)
			l.Warnings = append(l.Warnings, u.pub.warnings()...)
			if reason != "" {
				l.Held, l.Skipped, l.Unpublished = u.pub.held, reason, reason
				if u.pub.stale {
					l.Settled = true
					return l
				}
			}
		}
		return settle(u)
	}
	l.Reasons = append(l.Reasons, r.reason)
	if r.refused {
		l.Refused = r.reason
	}
	if ask.Publish && !retry && !rec.AwaitsPublisher() {
		if rec.State == note.InProgress {
			l.Unpublished = r.reason // no report to publish
		}
		return l
	}
	// A worker that reported its changes ready has stopped on purpose: its idling is no stall.
	l.Awaiting = rec.AwaitsPublisher()
	if (l.Awaiting || retry) && d.Publish != nil {
		// Applied by an earlier refresh, its report waits on the publisher: read it again.
		if r = d.readReport(ctx, rec, ""); r.reason != "" {
			l.Unpublished = r.reason
			l.Reasons = append(l.Reasons, "not published: "+r.reason)
		} else if r.rep.Hash != rec.Report || r.rep.State != publish.ReportInReview {
			l.Unpublished = "the report changed since it was applied"
			l.Reasons = append(l.Reasons, "not published: "+l.Unpublished)
		} else {
			u.To = u.From // no move of its own: a reviewer's dispatch or a failed publish plans none
			pu, reason := d.publishUpdate(ctx, u, rec, members, r.rep, tool, ask.Force)
			l.Held = pu.pub.held
			l.Warnings = append(l.Warnings, pu.pub.warnings()...)
			// A refused run tried again that fails stays refused: refresh would not take it up.
			if !pu.pub.stale && (!retry || reason == "") && (ask.Publish || len(pu.Followups) > 0 || pu.pub.phase != rec.Phase || (pu.pub.summary != "" && pu.pub.summary != rec.Summary)) {
				l.Update = &pu
			}
			if reason == "" {
				l.Settled = true
				return l
			}
			l.Unpublished = reason
			l.Reasons = append(l.Reasons, reason)
		}
	}
	return l
}

// asked reports whether ask has anything to do with rec's run.
func (d Deps) asked(rec *record.Record, ask Ask) bool {
	open := rec.State == note.InProgress || rec.State == note.Waiting
	return d.Has(rec) || ask.Publish && open && rec.WS != "" && (rec.AwaitsPublisher() || rec.Phase == record.PhaseRefused)
}

// mergeBranches is had with every branch of pushed it lacks, in order.
func mergeBranches(had, pushed []string) []string {
	out := append([]string(nil), had...)
	for _, b := range pushed {
		if !slices.Contains(out, b) {
			out = append(out, b)
		}
	}
	return out
}
