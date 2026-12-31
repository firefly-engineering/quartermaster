package run

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/firefly-engineering/quartermaster/worklog/internal/dispatch"
	"github.com/firefly-engineering/quartermaster/worklog/internal/engine"
	"github.com/firefly-engineering/quartermaster/worklog/internal/environment"
	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
	"github.com/firefly-engineering/quartermaster/worklog/internal/publish"
	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
)

// Ask says why a caller has a run settled. The zero value is the reconciler's.
type Ask struct {
	// Probe only reads which report would be applied (Result.Report): no lock, nothing filed,
	// published, written or started, so a run in a guest that is stopped has none. It is `worklog reports`.
	Probe bool
	// Publish is the developer's `worklog publish`: a run the publisher refused is tried again, and
	// its worker is not looked at.
	Publish bool
	Force   bool // past the deny, size and review gates
	// Head is the top commit a Force is for, "" for any: the gates judge others as with no Force.
	Head string
	// Past are the gates a Force may pass, nil for each that --force passes: when another refuses too, they
	// all judge as with no Force.
	Past []string
}

// tool names the mutations made for a, in the vault's commits.
func (a Ask) tool() string {
	if a.Publish {
		return "publish"
	}
	return "refresh"
}

// Result is what settling a record's run came to. The record is written already.
type Result struct {
	// Record is the record as it now is, read or written since the caller read it; nil when it was
	// not read again.
	Record *record.Record
	// Settled says the run settled the record: the caller checks nothing more of it.
	Settled bool
	Applied *Applied // what was written; nil for nothing
	// Why is why the run left the record as it was, or did not publish it; "" when it did what was
	// asked.
	Why  string
	Held string // why the publish was held for the signing agent; "" when not held
	// Waits is the environment that the run's next agent, for a rework, a response or a rebase, waits
	// for, not prepared for the project; nil for none.
	Waits *environment.NotReadyError
	// Started says that the run's next agent, for a rework, a response or a rebase, was started, in the
	// environment that Record names: it is prepared for the project.
	Started bool
	// Read is AllRead, of a run that is not Settled, when its report was read, or found not there, with no agent
	// left to write another, and nothing of it is left to take in or to tell. Only a WAITING run's is.
	Read     environment.Reading
	Report   string // for Ask.Probe: the hash of the report not applied yet; "" for none
	Warnings []string
	Files    engine.FilesResult // the mutation that wrote Applied
}

// Applied is one change a run made to its record. The reconciler reports its own changes with it
// too (refresh.Applied), so the tags are the refresh tool's result.
type Applied struct {
	Item      string   `json:"item" jsonschema:"the record's id"`
	Ref       string   `json:"ref,omitempty" jsonschema:"its issue or PR, owner/repo#N or <workspace>/<TEAM>-<N>"`
	From      string   `json:"from" jsonschema:"the state it was in"`
	To        string   `json:"to" jsonschema:"the state it is in; the same as from for a reply"`
	Summary   string   `json:"summary,omitempty" jsonschema:"the evidence, written as its summary, its URLs moved to pr and links"`
	PR        string   `json:"pr,omitempty" jsonschema:"an open record with no pr: the pull request its summary links, set as its pr"`
	Report    string   `json:"report,omitempty" jsonschema:"a sandboxed worker's report applied: its content hash, kept on the record"`
	Publish   string   `json:"publish,omitempty" jsonschema:"a sandboxed worker's IN_REVIEW report: awaiting, its changes wait to be published; review, they wait on the reviewer's recommendations (the review stage); rework, a second agent implements the work again; respond, a new agent answers the review's recommendations; sent-back, its changes conflict with trunk, so its worker rebases them before any PR is opened; held, the signing agent could not sign so the publish waits; published, the publisher pushed them and opened the PRs; refused, a gate refused them"`
	Branches  []string `json:"branches,omitempty" jsonschema:"a sandboxed run published: the branches pushed, bottom of the stack first"`
	Forced    []string `json:"forced,omitempty" jsonschema:"a sandboxed run published with --force: the gates passed by force"`
	Followups []string `json:"followups,omitempty" jsonschema:"a sandboxed worker's follow-ups filed as issues: their URLs"`
}

// Headline says a in one line, for a commit message.
func (a Applied) Headline() string {
	s := a.Item
	if a.From != a.To {
		s += " " + a.From + " to " + a.To
	}
	if a.PR != "" {
		s += " pr set"
	}
	if a.Publish != "" {
		s += " " + a.Publish
	}
	if len(a.Followups) > 0 {
		s += " follow-ups filed"
	}
	if len(a.Forced) > 0 {
		s += " forced past " + strings.Join(a.Forced, ", ")
	}
	return s
}

// did lists what a did outside the vault, which is there whatever becomes of the record: the
// branches pushed, the PR and the issues filed.
func (a Applied) did() []string {
	var out []string
	if len(a.Branches) > 0 {
		out = append(out, "pushed "+strings.Join(a.Branches, " "))
	}
	if a.PR != "" {
		out = append(out, "PR "+a.PR)
	}
	if len(a.Followups) > 0 {
		out = append(out, "filed "+strings.Join(a.Followups, " "))
	}
	return out
}

// unwritten is err, which kept a from being written on its record, naming what the run did by then.
func (a Applied) unwritten(did []string, err error) error {
	return fmt.Errorf("%s: not written on the record: %w", strings.Join(append([]string{a.Headline()}, did...), ", "), err)
}

// alreadyDone is why, for which a run's outcome is not written, with what the run did by then.
func alreadyDone(why string, did []string) string {
	if len(did) == 0 {
		return why
	}
	return why + " (already done: " + strings.Join(did, ", ") + ")"
}

// Settle is the one way into a record's run. It reads the run's report, files its follow-ups,
// publishes its changes and, of a run with nothing to say, asks whether its worker stopped; then
// it writes what that proves on the record, in a mutation of its own. A run with a report to look
// at is settled under the run lock (spec §7), which Settle takes, reading rec again under it, and
// releases once the record is written: the next caller reads that. A record with no run is left
// alone. members are a batch's, whose refs its PRs may close too. An error is a lock or a vault
// that failed; anything about the run itself is in the Result.
func (all Deps) Settle(ctx context.Context, rec *record.Record, members []*record.Record, ask Ask) (Result, error) {
	d := all.asRun(rec.WS)
	var res Result
	if ask.Probe {
		// What is asleep is not woken only to look: a refresh does that.
		if !d.has(rec) {
			return res, nil
		}
		if awake, err := d.collect(dispatch.PlacedOf(rec, rec.WS)).Awake(ctx); err == nil && awake {
			if r := d.readReport(ctx, rec, rec.Report); r.reason == "" {
				res.Report = r.rep.Hash
			}
		}
		return res, nil
	}
	if d.Store == nil || d.Date == "" {
		return res, errors.New("a record store and date are needed to settle a run")
	}
	if why := d.unplaced(rec, rec.WS); why != "" { // its worker is not looked at either: it may have reported
		if ask.Publish { // the reconciler warns of it for every record (Unplaced)
			res.Why = why
		}
		return res, nil
	}
	var o *outcome
	if d.asked(rec, ask) || ask.Publish && owesFollowups(rec) {
		unlock, err := d.lockRun(ctx)
		if err != nil {
			return res, err
		}
		defer unlock()
		// Another caller may have taken the run in since rec was read.
		if rec, err = d.Store.Get(rec.ID); err != nil {
			return Result{Settled: true, Why: "its run could not be looked at: " + err.Error()}, nil
		}
		if ask.Publish { // the reconciler has retried every record's
			r, err := d.retryFollowups(ctx, rec, ask)
			if err != nil {
				return res, err
			}
			rec, res.Warnings = r.Record, r.Warnings
			if r.Why != "" { // the record is gone or cannot be written: nothing more of its run can be
				res.Settled, res.Why = true, r.Why
				return res, nil
			}
		}
		res.Record = rec
		o = d.judge(ctx, rec, members, ask, &res)
	} else if !ask.Publish {
		if w := d.unboxed(ctx, rec); w != "" {
			res.Warnings = append(res.Warnings, w)
		}
		o = d.stopped(ctx, rec, "", &res)
	}
	if o == nil {
		if ask.Publish && res.Why == "" {
			res.Why = rec.ID + " is not awaiting publication"
			if rec.WS == "" {
				res.Why = rec.ID + " has no checkout"
			}
		}
		return res, nil
	}
	return d.write(ctx, o, ask, res)
}

// now is the time by the clock the records are stamped from.
func (d Deps) now() time.Time {
	if d.Store != nil && d.Store.Now != nil {
		return d.Store.Now()
	}
	return time.Now()
}

// lockRun takes the run lock (spec §7) and returns the function that releases it.
func (d Deps) lockRun(ctx context.Context) (func(), error) {
	if d.Store == nil {
		return nil, errors.New("a record store is needed to take the run lock")
	}
	return d.Store.Engine.LockRun(ctx)
}

// write writes o on its record and completes res with it. A record that is no longer the one o was
// judged on is left as it is, for the next look.
func (d Deps) write(ctx context.Context, o *outcome, ask Ask, res Result) (Result, error) {
	a := o.applied()
	started := o.agent != nil || o.sent != nil
	if o.sent != nil { // its dispatch wrote it
		res.Applied, res.Files = &a, o.sent.Note
		now, err := d.Store.Get(o.was.ID)
		if err != nil {
			return res, fmt.Errorf("%s: %w", a.Headline(), err)
		}
		res.Record, res.Started = now, started
		return res, nil
	}
	now, files, err := d.update(ctx, o.was, ask, a.Headline(), func(r *record.Record) error { return o.apply(r, d.Date) })
	if gone := (*notWrittenError)(nil); errors.As(err, &gone) {
		res.Settled = true
		res.Why = joinReasons(res.Why, alreadyDone(gone.Error(), o.did()))
		return res, nil
	}
	if err != nil {
		return res, a.unwritten(o.did(), err)
	}
	res.Record, res.Files, res.Started = now, files, started
	res.Applied = &a
	return res, nil
}

func joinReasons(reasons ...string) string {
	var out []string
	for _, r := range reasons {
		if r != "" {
			out = append(out, r)
		}
	}
	return strings.Join(out, "; ")
}

// has reports whether rec has a run to look at. It is published from outside (Settings.Published), so its worker
// reports through its checkout's report file, and rec is in progress, or waiting in a phase whose report is read
// again (vocab.PhaseTraits).
func (d Deps) has(rec *record.Record) bool {
	return d.Published != nil && d.Published(rec) && readsReport(rec)
}

// readsReport reports whether rec is at a point where its worker's report would be read.
func readsReport(rec *record.Record) bool {
	return rec.State == note.InProgress || reportWasRefused(rec) || reportWaiting(rec)
}

// Unplaced is what is held up of rec's run, one line for each environment that one of its checkouts was
// claimed in and that the configuration no longer has, or cannot build: no other takes its place. None
// when there is none, and for a record that names no environment.
func (d Deps) Unplaced(rec *record.Record) (lines []string) {
	run := d.unplaced(rec, rec.WS)
	if run != "" {
		lines = append(lines, run)
	}
	if run == "" || rec.SpareEnvironment != rec.Environment {
		if spare := d.unplaced(rec, rec.SpareWS); spare != "" {
			lines = append(lines, spare)
		}
	}
	return lines
}

// Misplaced reports whether Unplaced has a line for ws, a checkout of rec, which cannot be removed.
func (d Deps) Misplaced(rec *record.Record, ws string) bool { return d.unplaced(rec, ws) != "" }

// unplaced is Unplaced's line for ws, the run's checkout or its spare one, "" for none.
func (d Deps) unplaced(rec *record.Record, ws string) string {
	name := rec.EnvironmentOf(ws)
	if ws == "" || name == "" {
		return ""
	}
	missing := d.Environment.Missing(dispatch.PlacedOf(rec, ws))
	if missing == nil {
		return ""
	}
	held, until := "its checkout cannot be removed", "it is"
	switch {
	case ws == rec.SpareWS:
		held = "its spare checkout cannot be removed"
	case rec.State == note.InProgress || rec.State == note.Waiting:
		held, until = "its report is not read, its changes are not published and its checkout cannot be removed", "the run is finished"
	}
	if _, ok := errors.AsType[environment.NoMachineError](missing); ok {
		return fmt.Sprintf("its run is on machine %q, which the configuration no longer has: %s: configure [machine.%s] again until %s",
			rec.Machine, held, rec.Machine, until)
	}
	return fmt.Sprintf("its run was claimed in environment %q, which the configuration no longer has, or cannot build: "+
		"%s: configure [environment.%s] again until %s", name, held, name, until)
}

// unboxed warns of a sandboxed run the configuration no longer sandboxes: its record, from before the
// key, does not say where it works, or the environment it names was made the host. No refresh reads its report or publishes its changes. It is
// told by what only a sandboxed run leaves, a report not applied yet or a wait on the publisher. "" for any other.
func (d Deps) unboxed(ctx context.Context, rec *record.Record) string {
	if d.Published == nil || rec.WS == "" || rec.Environment == environment.None || d.Published(rec) {
		return ""
	}
	switch open := rec.State == note.InProgress || rec.State == note.Waiting; {
	case open && rec.AwaitsPublisher():
	case readsReport(rec) && d.readReport(ctx, rec, rec.Report).reason == "":
	default:
		return ""
	}
	again := "name its project's sandboxed environment again"
	if rec.Environment != "" {
		again = fmt.Sprintf("make [environment.%s] a sandboxed one again", rec.Environment)
	}
	return rec.ID + ": its run was sandboxed and, by the configuration, no longer is, so its report is not read and " +
		"its changes are not published: " + again + " until the run is finished"
}

// asked reports whether ask has anything to do with rec's run.
func (d Deps) asked(rec *record.Record, ask Ask) bool {
	open := rec.State == note.InProgress || rec.State == note.Waiting
	return d.has(rec) || ask.Publish && open && rec.WS != "" && (rec.AwaitsPublisher() || rec.Phase == record.PhaseRefused)
}

// judge looks at the run of rec, as read under the run lock, and returns what it proves of the
// record, nil for nothing to write. It does what that takes: filing, dispatching, publishing. Of
// res it sets whether the record is settled, why not, and what to report besides.
func (d under) judge(ctx context.Context, rec *record.Record, members []*record.Record, ask Ask, res *Result) *outcome {
	if !d.asked(rec, ask) {
		return nil
	}
	// Why nothing came of it, as the reconciler reports it and as `worklog publish` does.
	why := func(refresh, publish string) {
		if ask.Publish {
			if publish != "" {
				res.Why = publish
			}
			return
		}
		res.Why = joinReasons(res.Why, refresh)
	}
	if ask.Publish && d.Publish == nil {
		why("", "publishing is not configured")
		return nil
	}
	o := newOutcome(rec)
	// A refused run has no new report taken in: only the one applied is published again, below.
	retry := ask.Publish && rec.Phase == record.PhaseRefused
	r := reportRead{reason: "its publish was refused"}
	switch {
	case retry:
	case !ask.Publish && d.rested(ctx, rec):
		r = reportRead{reason: fmt.Sprintf("its report was read, then its environment stopped: `worklog publish %s` reads it again", rec.ID)}
	default:
		idle, err := false, error(nil)
		if !ask.Publish && rec.State == note.Waiting { // before the read: see environment.Collected.Idle
			idle, err = d.collect(dispatch.PlacedOf(rec, rec.WS)).Idle(ctx)
		}
		if err != nil { // the read would wait for the same answer
			r = unreadable(err)
		} else {
			r = d.readReport(ctx, rec, rec.Report)
		}
		res.Read = environment.Reading(idle && r.reason != "" && !r.unchecked)
	}
	settled := func(o *outcome) *outcome {
		res.Settled = true
		return o
	}
	// A rework whose report is refused falls back to the first implementation, once its agent
	// has stopped: until then it may be writing it.
	if reworking(rec) && r.refused && !r.unchecked {
		stopped := true
		if rec.Pane != "" {
			s, _ := d.worker(ctx, rec)
			stopped = s.summary != ""
		}
		if stopped {
			why("", "the rework's report was refused: the next refresh publishes the first implementation")
			o.fallBack(r.reason)
			return settled(o)
		}
	}
	if reportWasRefused(rec) {
		// Whatever is planned now starts from IN_PROGRESS.
		switch {
		case r.reason == "":
			o.resumed("its report passes now")
		case r.refused && !r.unchecked && rec.Gate == "":
			// Refused before its reason was kept: its summary may be reworded, so only the reason
			// is written, once a check finds it. No summary then tells `worklog publish` why it
			// published nothing.
			why("", r.reason)
			o.phase, o.gate = record.PhaseRefusedReport, publish.PlainText(r.reason)
			return settled(o)
		case r.refused && !r.unchecked && publish.PlainText(r.reason) != rec.Gate:
			// Another reason than the one the record waits on. What the worker that left it does,
			// only rex says: one that fails, or a worker back at work, leaves the summary until a
			// later refresh.
			var stopped stop
			if rec.Pane != "" {
				if stopped, _ = d.worker(ctx, rec); stopped.summary == "" {
					res.Read = environment.Unread // why it was refused is not on the record yet
					break
				}
			}
			o.resumed("its report passes now")
			o.refusedReport(r.reason, stopped.refusedWorker(rec.Pane))
			return settled(o)
		}
	} else if reportWaiting(rec) {
		switch {
		case r.reason == "":
			// A worker answered in its pane reports from IN_PROGRESS.
			o.resumed("report received")
		case r.refused:
			// A worker that stopped on a bad report surfaces why, and reportWasRefused keeps reading it.
			if rec.Pane != "" {
				if stopped, _ := d.worker(ctx, rec); stopped.summary != "" {
					o.resumed("report received")
					o.refusedReport(r.reason, stopped.refusedWorker(rec.Pane))
					return settled(o)
				}
			}
			res.Read = environment.Unread // why it was refused is not on the record: only reading it again tells
		}
	}
	if r.reason == "" {
		res.Settled = true
		o.takeReport(r.rep)
		if o.answered = publish.ApplyAnswers(rec.DevReview, r.rep.Answers); o.answered != nil {
			rec = rec.Clone()
			rec.DevReview = o.answered
		}
		if rec.Stage == record.StageRespond && r.rep.State == publish.ReportInReview {
			items, err := publish.ApplyResponses(rec.Recommendations, rec.ReviewRound, r.rep.Responses)
			if err == nil { // readReport checked them
				o.items = items
				with := rec.Clone()
				with.Recommendations = items
				rec = with
			}
		}
		keeps := r.rep.KeepFirst != ""
		if reworking(rec) && r.rep.State == publish.ReportInReview && !keeps {
			o.rework = &publish.Rework{Outcome: publish.ReworkAdopted, Report: rec.Rework.Report}
			with := rec.Clone()
			with.Rework = o.rework
			rec = with
		}
		// A first implementation a rework may supersede has its follow-ups filed by the
		// publishing, once it knows.
		held := r.rep.State == publish.ReportInReview && !keeps && d.Publish != nil && d.mayRework(ctx, rec)
		if len(r.rep.Followups) > 0 && !held {
			var warnings []string
			o.followups, warnings = d.followUps(ctx, rec, r.rep)
			res.Warnings = append(res.Warnings, warnings...)
			with := rec.Clone()
			with.Followups = mergeFollowups(rec.Followups, o.followups)
			rec = with
		}
		if keeps {
			why("", "the rework kept the first implementation: the next refresh publishes it")
			o.switchBack(publish.ReworkKept, r.rep.KeepFirst)
			return o
		}
		if r.rep.State == publish.ReportInReview && d.Publish != nil {
			reason := d.publish(ctx, o, rec, members, r.rep, ask)
			res.Held, res.Waits, res.Warnings = o.held, o.waits, append(res.Warnings, o.warnings...)
			why(reason, reason)
			if o.stale {
				return nil
			}
		}
		return o
	}
	why(r.reason, "")
	if ask.Publish && !retry && !rec.AwaitsPublisher() {
		if rec.State == note.InProgress {
			why("", r.reason) // no report to publish
		}
		return nil
	}
	if !rec.AwaitsPublisher() && !retry {
		refused := ""
		if r.refused {
			refused = r.reason
		}
		return d.stopped(ctx, rec, refused, res)
	}
	// A worker that reported its changes ready has stopped on purpose: its idling is no stall.
	if d.Publish == nil {
		return nil
	}
	// Applied by an earlier refresh, its report waits on the publisher: read it again.
	r = d.readReport(ctx, rec, "")
	if r.reason == "" && (r.rep.Hash != rec.Report || r.rep.State != publish.ReportInReview) {
		r.reason = "the report changed since it was applied"
	}
	if r.reason != "" {
		why("not published: "+r.reason, r.reason)
		return nil
	}
	reason := d.publish(ctx, o, rec, members, r.rep, ask)
	res.Held, res.Waits, res.Warnings, res.Settled = o.held, o.waits, append(res.Warnings, o.warnings...), reason == ""
	if reason == "" {
		res.Why = "" // that its report was applied already no longer matters: it is published
	}
	why(reason, reason)
	// A refused run tried again that fails stays refused: refresh would not take it up.
	if o.stale || retry && reason != "" {
		return nil
	}
	if ask.Publish || o.sent != nil || len(o.followups) > 0 || o.phase != rec.Phase || o.to != rec.State || o.gate != "" && o.gate != rec.Gate || o.hold != nil && o.hold.changes(rec) {
		return o
	}
	return nil
}

// rested reports whether rec, WAITING, has nothing new to read: its environment was put to rest once its report
// was read, and reading it would only start that again. What cannot tell is read.
func (d Deps) rested(ctx context.Context, rec *record.Record) bool {
	if rec.State != note.Waiting {
		return false
	}
	rested, err := d.collect(dispatch.PlacedOf(rec, rec.WS)).Rested(ctx)
	return err == nil && rested
}

// stopped is the move to WAITING of rec, in progress, whose fresh dispatch's worker stopped
// without moving it; nil, with why, when it did not. refused is why the report it left failed a
// check, "" for none: such a worker is not silent. The run of an unsandboxed worker is looked at
// here alone, with no lock: it has nothing to file or publish.
func (d Deps) stopped(ctx context.Context, rec *record.Record, refused string, res *Result) *outcome {
	if rec.Pane == "" || rec.WS == "" || rec.State != note.InProgress {
		return nil
	}
	s, reason := d.worker(ctx, rec)
	if s.summary == "" {
		res.Why = joinReasons(res.Why, reason)
		return nil
	}
	res.Settled, res.Why = true, ""
	o := newOutcome(rec)
	if refused != "" {
		o.refusedReport(refused, s.refusedWorker(rec.Pane))
		return o
	}
	o.moves(note.Waiting, s.summary)
	o.phase = s.phase
	return o
}

// update makes edit on was's record in one engine mutation, whose headline is what, and returns the
// record as written. It is the one test that a record still is the one its run was judged on: when
// it changed meanwhile, or cannot be written, nothing is written and a *notWrittenError says why.
// What a run writes, it writes here, but for a follow-up's retry (retryFollowups).
func (d Deps) update(ctx context.Context, was *record.Record, ask Ask, what string, edit func(*record.Record) error) (now *record.Record, files engine.FilesResult, err error) {
	return d.mutate(ctx, was.ID, ask, what, func(r *record.Record) error {
		if why := changed(was, r); why != "" {
			return errors.New(why + " since it was read")
		}
		return edit(r)
	})
}

// mutate is update with no test of the record but that it is there.
func (d Deps) mutate(ctx context.Context, id string, ask Ask, what string, edit func(*record.Record) error) (now *record.Record, files engine.FilesResult, err error) {
	files, err = d.Store.Mutate(ctx, d.Date, ask.tool(), func(tx *record.Tx) (string, error) {
		r, err := tx.Get(id)
		if errors.Is(err, record.ErrNotFound) {
			return "", &notWrittenError{"it is gone since it was read"}
		}
		if err == nil {
			err = edit(r)
		}
		if err == nil {
			err = tx.Update(r)
		}
		if err != nil {
			return "", &notWrittenError{err.Error()}
		}
		now = r
		return what, nil
	})
	return now, files, err
}

// changed says what of was, the record a run was judged on, r no longer has; "" for nothing the
// judging went by.
func changed(was, r *record.Record) string {
	switch {
	case r.State != was.State:
		return fmt.Sprintf("it moved from %s to %s", was.State, r.State)
	case was.State == note.Waiting && r.Summary != was.Summary:
		return "its summary changed"
	case was.Ref != (note.Ref{}) && r.Ref.String() != was.Ref.String():
		return fmt.Sprintf("its ref changed from %s", was.Ref)
	case r.WS != was.WS || r.Pane != was.Pane || r.PaneMachine != was.PaneMachine:
		return "its marker changed"
	case r.Report != was.Report:
		return "its report changed"
	case r.Phase != was.Phase:
		return "its phase changed"
	case (r.Rework == nil) != (was.Rework == nil) || r.Rework != nil && *r.Rework != *was.Rework:
		return "its rework changed"
	}
	return ""
}

// notWrittenError is a record that is no longer the one its run was judged on, or that cannot be
// read or written: nothing was written, and the run is left for the next refresh. It concerns that
// record alone, unlike a lock or a vault that failed.
type notWrittenError struct{ reason string }

func (e *notWrittenError) Error() string { return e.reason }
