package record

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/firefly-engineering/quartermaster/internal/vocab"
	"github.com/firefly-engineering/quartermaster/worklog/internal/runlog"
)

// AgentRun is a record's run (GLOSSARY, "Run"): the marker of the agent at work on it, how far it
// got, and what it did. It is one value, and its methods are the one place that decides what of it
// outlives a claim, a move, a reopen or an unclaim (ADR 0028): a field added here goes with the
// run unless one of them keeps it. The run package fills in what a run comes to.
type AgentRun struct {
	Pane string // the dispatch marker: the pane last sent to; SetPane changes it
	// PaneMachine is the configured machine whose rex server has Pane, by its name, when it is another
	// than this one; "" is this one. It is not always Machine: the reviewer of a run elsewhere works here.
	PaneMachine string
	WS          string // the dispatch marker: a fresh dispatch's workspace
	// Environment is the one the run was claimed in, whatever the configuration says since: its name,
	// environment.BySandbox or environment.None. "" is a session's, or a record from before the key,
	// whose environment is the configuration's to say (config.Config.Place). It is known while WS is
	// left, to be collected from and removed.
	Environment string
	// Machine is the configured machine the run was claimed on (ADR 0033), by its name; "" is the main
	// machine with no name of its own, a session's, or a record from before the key. A rework is made on
	// its run's machine, so it is SpareWS's too, and known while either checkout is left.
	Machine        string
	Model          string // the model the record's worker runs on, by its config name (ADR 0024); "" before a send
	Harness        string // the harness it runs through, by its config name
	HarnessVersion string // the version of Harness the run's last agent started on, "" when unknown
	// Session is the id of the claude session of a fresh dispatch's worker, which a later dispatch
	// on the same channel and checkout resumes (spec §9.2); "" for a harness of another kind,
	// antigravity too.
	Session string
	// Account is the account that session was started on, "" for none. An antigravity worker has one
	// and no Session: it marks that the checkout has a conversation to continue.
	Account string
	// Report is the hex SHA-256 of the last report file refresh applied from a sandboxed worker
	// (ADR 0025), so the same file is not applied twice.
	Report string
	// Phase is how far the run has got, "" for none (ADR 0028).
	Phase Phase
	// Stage is which agent's turn the run is at, "" for none (ADR 0029).
	Stage Stage
	// ReviewOwed is whether the run was claimed with a review stage, which it then keeps whatever its
	// project's stages are since; NextOwesReview decides it at a claim. False is a run claimed with none,
	// or a record from before the key: the configuration alone says whether that one is reviewed.
	ReviewOwed bool
	// Rework is the run's rework (ADR 0029), or the settled one of a run before it, nil for none.
	Rework *runlog.Rework
	// SpareWS is the run's other checkout beside WS, the one a rework left unused, which refresh
	// removes once the run is published or the record finished. A claim keeps it.
	SpareWS string
	// SpareEnvironment is Environment for SpareWS, which a claim in another environment leaves where
	// it is.
	SpareEnvironment string
	// ReviewRound is how many reviewers the run has been given, 0 for none: what caps the loop of
	// review and respond. Recommendations are those of every round of this run, with what was done
	// with each.
	ReviewRound     int
	Recommendations []runlog.ReviewItem
	// AdviceNotKept is how much advice the review of ReviewRound gave, the run's final one, which
	// Recommendations leaves out (publish.FinalReview).
	AdviceNotKept int
	// Earlier are the recommendations of the record's runs before this one, oldest first and at
	// most maxEarlier: a claim moves them here. The PR's body lists them, and nothing else reads
	// them, so they count in no loop.
	Earlier []runlog.ReviewItem
	// ConflictRound is how many times the run was sent back to its worker because its first publish
	// would conflict with trunk, 0 for none: what caps that loop. The claim that sends it back counts
	// it (dispatch.Dispatcher.SendBackConflict), and any other claim starts from 0.
	ConflictRound int
	// Decisions are those the run put to a model (ADR 0030), in the order asked.
	Decisions []runlog.Decision
	// DevReview is the developer's last review of the run's changes before they were published, with the
	// answers of its worker, nil for none. A claim keeps it until the run is published, as the run it
	// starts goes on with those changes.
	DevReview *runlog.DevReview
	// Gate is what stops the run, and the reason its summary was written for: the gate that refused
	// one in PhaseRefused, why the report of one in PhaseRefusedReport was refused, or what the
	// publish of one that awaits the publisher was last held for. ReviewerStopped is why the reviewer
	// of a refused run stopped with no recommendations, when that is the refusal. No other phase
	// has either.
	Gate            string
	ReviewerStopped string
	// Refusal is what the question of a run in PhaseRefused is made of, nil for one refused before
	// the record kept it. No other phase has it.
	Refusal *runlog.Refusal
	// HeldReason is why the publish of a run that awaits the publisher is held for the signing agent, in
	// plain words, and HeldSince (SinceLayout) when that hold began; "" for one that is not held.
	// HoldOverdue is that the hold outlasted `[refresh] held_after`: it is then the developer's to
	// resolve (WaitsOnDeveloper). Hold sets them and Release clears them.
	HeldReason, HeldSince string
	HoldOverdue           bool
	// Branches are the branches the publisher pushed for the record's run, bottom of the stack
	// first: a later report of the run may update them, and no one else's (spec §9.2).
	Branches []string
	// Forced are the publisher gates passed by `--force` on the run's last publish, in gate order;
	// cleared when a later publish passes every gate or when the record closes (spec §9.2).
	Forced []string
	// Followups are the issues a sandboxed worker's reports suggested beside its ticket, as
	// the publisher filed them or has yet to (spec §9.2).
	Followups []Followup
	// Blocked is set by refresh while the agent in Pane waits at a prompt.
	Blocked bool
	// Unattended records that the agent in Pane was started unattended (task_dispatch with
	// unattended: true, or a sandboxed run's rework, review or respond stage).
	Unattended bool
}

// AwaitsPublisher reports whether the run's reported changes wait on the publisher: awaiting
// publication, or a reviewer's recommendations.
func (a *AgentRun) AwaitsPublisher() bool {
	return a.Phase == PhaseAwaiting || a.Phase == PhaseReview
}

// Progress is how far r's run has got, for the rule that says what it does next.
func (r *Record) Progress() runlog.Progress {
	return runlog.Progress{Batch: r.Kind == KindBatch, Phase: r.Phase, Stage: r.Stage, Rework: r.Rework, Spare: r.SpareWS != "",
		Branches: r.Branches, Round: r.ReviewRound, Recommendations: r.Recommendations, ConflictRound: r.ConflictRound}
}

// StartRun marks a record just claimed for a dispatch as having a run at work, at its first stage.
func (a *AgentRun) StartRun() { a.Phase, a.Stage = PhaseWorking, StageImplement }

// NextOwesReview reports whether the run that a claim is about to start after a owes a review: one that
// has a review stage does (staged), and so does a run sent back, when a owed one or was at its
// review, or answering one, whatever became of the stage since. It is asked before the claim, which
// ends a.
func (a *AgentRun) NextOwesReview(staged, sentBack bool) bool {
	return staged || sentBack && (a.ReviewOwed || a.Stage == StageReview || a.Stage == StageRespond)
}

// EnvironmentOf is the environment recorded for ws, the run's checkout or its spare one.
func (a *AgentRun) EnvironmentOf(ws string) string {
	if ws != "" && ws == a.SpareWS {
		return a.SpareEnvironment
	}
	return a.Environment
}

// WorkIn makes ws the run's checkout. A spare one it now works in is a spare no longer.
func (a *AgentRun) WorkIn(ws string) {
	a.WS = ws
	if a.SpareWS == ws {
		a.SpareWS, a.SpareEnvironment = "", ""
	}
}

// Reach has the run get as far as p. gate and reviewerStopped are what stops its publish, "" for
// nothing (Gate).
func (a *AgentRun) Reach(p Phase, gate, reviewerStopped string) {
	a.Phase, a.Gate, a.ReviewerStopped, a.Refusal = p, gate, reviewerStopped, nil
}

// Refuse is Reach of PhaseRefused, with f what the question it asks is made of.
func (a *AgentRun) Refuse(gate, reviewerStopped string, f *runlog.Refusal) {
	a.Reach(PhaseRefused, gate, reviewerStopped)
	a.Refusal = f
}

// Hold says that the run's publish is held at now, for why, in plain words. A hold keeps the time it
// began, whatever else it is held for since, and is the developer's while it has lasted longer than after:
// each hold answers that anew, so a changed after applies to a hold under way.
func (a *AgentRun) Hold(why string, now time.Time, after time.Duration) {
	a.HeldReason = why
	since, err := time.ParseInLocation(SinceLayout, a.HeldSince, now.Location())
	if err != nil { // a new hold, or a time edited into none
		a.HeldSince, a.HoldOverdue = now.Format(SinceLayout), false
		return
	}
	a.HoldOverdue = now.Sub(since) > after
}

// Release says that the run's publish is not held, or no longer.
func (a *AgentRun) Release() { a.HeldReason, a.HeldSince, a.HoldOverdue = "", "", false }

// Turn has the run go to stage s.
func (a *AgentRun) Turn(s Stage) { a.Stage = s }

// StartRework has a second implementer work in ws, in the run's environment: the first's checkout is
// the spare from then, and its report the rework's to answer for. heads is Rework.Heads.
func (a *AgentRun) StartRework(ws, heads string) {
	a.SpareWS, a.WS = a.WS, ws
	a.SpareEnvironment = a.Environment
	a.Rework, a.Report = &runlog.Rework{Report: a.Report, Heads: heads}, ""
}

// BackToFirst returns the run to its first implementation, with rw what became of the rework. The
// rework's session is not one to resume in the first's checkout.
func (a *AgentRun) BackToFirst(rw *runlog.Rework) {
	a.WS, a.SpareWS = a.SpareWS, a.WS
	a.Environment, a.SpareEnvironment = a.SpareEnvironment, a.Environment
	a.Rework, a.Report = rw, rw.Report
	a.Session, a.Account = "", ""
}

// maxEarlier is the recommendations of earlier runs a record keeps: the newest.
const maxEarlier = 100

// endDropping ends the run, for the next to start its own from nothing. What stays is not the
// run's alone: the marker, which the next claim replaces, the checkouts on disk with their environments, the branches
// pushed with the gates forced for them, and the follow-ups, which are issues.
func (a *AgentRun) endDropping() {
	a.Phase, a.Stage, a.Gate, a.ReviewerStopped, a.Refusal = "", "", "", "", nil
	a.Release()
	a.ReviewOwed = false // the next run's is NextOwesReview's to say
	a.Report = ""        // any report in the checkout is the next run's
	a.ReviewRound, a.Recommendations, a.AdviceNotKept, a.Earlier, a.Rework = 0, nil, 0, nil, nil
	a.ConflictRound = 0
	a.DevReview = nil
	a.Decisions = nil // the next run asks anew (ADR 0030)
	a.Blocked, a.Unattended = false, false
}

// endKeeping is endDropping, but for what the PR's body says of the run: its recommendations move
// to Earlier, and a rework that has an outcome stays. So does the developer's review of a run not
// published yet, whose changes the next one goes on with.
func (a *AgentRun) endKeeping() {
	earlier, rework := slices.Concat(a.Earlier, a.Recommendations), a.Rework
	settled := a.reworkSettled()
	review := a.DevReview
	if a.Phase == PhasePublished {
		review = nil
	}
	a.endDropping()
	a.DevReview = review
	a.Earlier = earlier[max(0, len(earlier)-maxEarlier):]
	if settled {
		a.Rework = rework
		a.unpin()
	}
}

// unpin has an agent go on with the run's changes, which are then no longer the first implementation's as
// its rework began.
func (a *AgentRun) unpin() {
	if a.Rework != nil && a.Rework.Heads != "" {
		rw := *a.Rework
		rw.Heads = ""
		a.Rework = &rw
	}
}

// Respond has a new agent answer the run's review, in its checkout.
func (a *AgentRun) Respond() { a.unpin() }

// reopen leaves nothing of the run but its spare checkout, with that one's environment and machine, its follow-ups, and, when the PR it
// published is still open, its branches and history.
func (a *AgentRun) reopen(prOpen bool) {
	was := *a
	*a = AgentRun{SpareWS: was.SpareWS, SpareEnvironment: was.SpareEnvironment, Machine: was.Machine, Followups: was.Followups}
	if prOpen && len(was.Branches) > 0 {
		was.endKeeping()
		a.Branches, a.Earlier, a.Rework = was.Branches, was.Earlier, was.Rework
	}
}

// restore puts back was, the run as it was before a claim. What a claim leaves alone stays as it
// is now: another write may have changed it since.
func (a *AgentRun) restore(was *AgentRun) {
	now := *a
	*a = was.clone()
	a.Branches, a.Forced, a.Followups = now.Branches, now.Forced, now.Followups
}

// moved is a change of the record's state by anything but the run: it ends what the phase said,
// but for a wait on the publisher, and that a closed record's run was published.
func (a *AgentRun) moved(closes bool) {
	if a.AwaitsPublisher() || closes && a.Phase == PhasePublished {
		return
	}
	if a.Phase == PhasePublished {
		a.DevReview = nil // the next claim no longer knows that it was published
	}
	a.Phase = ""
}

// restated is a record given a reason of its own to wait: it ends the phase it had.
// A refused publish stays one, to be tried again.
func (a *AgentRun) restated() {
	if a.Phase != PhaseRefused {
		a.Phase = ""
	}
}

// closed is the record's close. A published run stays as the record of what was published; any
// other is dropped, but for its applied report and the wait on the publisher moved keeps.
func (a *AgentRun) closed() {
	a.Forced = nil
	if a.Phase == PhasePublished {
		return
	}
	phase, report := a.Phase, a.Report
	a.endDropping()
	a.Phase, a.Report = phase, report
}

// settle drops what the phase, the marker and the checkouts no longer allow. open is the record's.
func (a *AgentRun) settle(open bool) {
	if a.Phase != PhaseRefused {
		a.ReviewerStopped, a.Refusal = "", nil
		if a.Phase != PhaseRefusedReport && !a.AwaitsPublisher() {
			a.Gate = ""
		}
	}
	if !open || !a.AwaitsPublisher() {
		a.Release()
	}
	if a.Pane == "" {
		a.PaneMachine = ""
	}
	a.settlePlaces()
	if !open || a.Pane == "" {
		a.Blocked, a.Unattended = false, false
	}
}

// settlePlaces drops the environment of each checkout that is not left, and the machine with the last.
func (a *AgentRun) settlePlaces() {
	if a.WS == "" {
		a.Environment = ""
	}
	if a.SpareWS == "" {
		a.SpareEnvironment = ""
	}
	if a.WS == "" && a.SpareWS == "" {
		a.Machine = ""
	}
}

func (a *AgentRun) reworkSettled() bool { return a.Rework != nil && a.Rework.Outcome != "" }

// waits gives the run of a WAITING record, when it has no phase, the one summary says it waits in.
// It is called at the transition, whose words are the agents' protocol, and on the write of a
// record that waits with no phase, as one from before the key does. No read derives a phase, and a
// record that has one keeps it.
func (a *AgentRun) waits(summary string) {
	if a.Phase != "" {
		return
	}
	if p, ok := AskedPhase(summary); ok {
		a.Phase = p
		return
	}
	if _, ok := cutStopped(summary); ok {
		a.refusedBy(summary)
		return
	}
	switch {
	case strings.HasPrefix(summary, ReportRefusedPrefix):
		a.Phase = PhaseRefusedReport
	case strings.HasPrefix(summary, StalledPrefix):
		a.Phase = PhaseStalled
	case strings.HasPrefix(summary, ExitedPrefix):
		a.Phase = PhaseExited
	}
}

// refusedBy is a refused publish whose gate, and why its reviewer stopped, only summary says.
func (a *AgentRun) refusedBy(summary string) {
	a.Phase, a.Refusal = PhaseRefused, nil
	rest, _ := cutStopped(summary)
	rest, ok := strings.CutPrefix(rest, " ")
	if !ok {
		return
	}
	gate, reason, ok := strings.Cut(rest, ": ")
	if !ok {
		return
	}
	a.Gate = gate
	if gate == runlog.GateReview {
		if why, ok := strings.CutPrefix(reason, runlog.ReviewerStoppedReason); ok {
			a.ReviewerStopped = why
		}
	}
}

// clone is a deep copy.
func (a *AgentRun) clone() AgentRun {
	c := *a
	c.Branches = slices.Clone(a.Branches)
	c.Forced = slices.Clone(a.Forced)
	c.Followups = slices.Clone(a.Followups)
	c.Recommendations = slices.Clone(a.Recommendations)
	c.Earlier = slices.Clone(a.Earlier)
	c.Decisions = slices.Clone(a.Decisions)
	c.Refusal = a.Refusal.Clone()
	c.DevReview = a.DevReview.Clone()
	if a.Rework != nil {
		rw := *a.Rework
		c.Rework = &rw
	}
	return c
}

// decode reads the run's keys of m. summary is the record's, for a refusal of a record written
// before `phase` and `gate` were keys.
func (a *AgentRun) decode(m *yaml.Node, str func(key string) string, summary string) (err error) {
	a.Pane, a.WS, a.SpareWS = str(KeyPane), str(KeyWS), str(KeySpareWS)
	a.PaneMachine = str(KeyPaneMachine)
	a.Environment, a.SpareEnvironment = str(KeyEnvironment), str(KeySpareEnv)
	a.Machine = str(KeyMachine)
	a.Model, a.Harness, a.HarnessVersion = str(KeyModel), str(KeyHarness), str(KeyHarnessVersion)
	a.Session, a.Account = str(KeySession), str(KeyAccount)
	a.Report = str(KeyReport)
	a.Gate, a.ReviewerStopped = str(KeyGate), str(KeyStopped)
	if a.Phase = Phase(str(KeyPhase)); a.Phase != "" && !a.Phase.Valid() {
		return fmt.Errorf("%s: %q is not a phase, want one of %v", KeyPhase, a.Phase, vocab.Phases())
	}
	if a.Phase == "" {
		switch p := Phase(str(KeyOldPublish)); p {
		case PhaseAwaiting, PhaseReview:
			a.Phase = p
		case PhaseRefused:
			a.refusedBy(summary)
		}
	}
	if a.Stage = Stage(str(KeyStage)); a.Stage != "" && !a.Stage.Valid() {
		return fmt.Errorf("%s: %q is not a stage, want one of %v", KeyStage, a.Stage, vocab.Stages())
	}
	if s := str(KeyRound); s != "" {
		if a.ReviewRound, err = strconv.Atoi(s); err != nil || a.ReviewRound < 0 {
			return fmt.Errorf("%s: %q is not a number of rounds", KeyRound, s)
		}
	}
	if s := str(KeyNotKept); s != "" {
		if a.AdviceNotKept, err = strconv.Atoi(s); err != nil || a.AdviceNotKept < 0 {
			return fmt.Errorf("%s: %q is not a count", KeyNotKept, s)
		}
	}
	if s := str(KeyConflict); s != "" {
		if a.ConflictRound, err = strconv.Atoi(s); err != nil || a.ConflictRound < 0 {
			return fmt.Errorf("%s: %q is not a number of rounds", KeyConflict, s)
		}
	}
	for _, k := range []struct {
		key  string
		into any
		want string
	}{
		{KeyRework, &a.Rework, "a mapping of the rework"},
		{KeyRecs, &a.Recommendations, "a list of recommendations"},
		{KeyEarlier, &a.Earlier, "a list of recommendations"},
		{KeyDecisions, &a.Decisions, "a list of the run's decisions"},
		{KeyRefusal, &a.Refusal, "a mapping of the refusal"},
		{KeyDevReview, &a.DevReview, "a mapping of the developer's review"},
	} {
		if v := value(m, k.key); v != nil && !isNull(v) {
			if err := v.Decode(k.into); err != nil {
				return fmt.Errorf("%s: want %s", k.key, k.want)
			}
		}
	}
	if a.Branches, err = list(m, KeyBranch); err != nil {
		return err
	}
	if a.Forced, err = list(m, KeyForced); err != nil {
		return err
	}
	// Anything but true is false: only this program writes these keys.
	a.Blocked = str(KeyBlocked) == "true"
	a.Unattended = str(KeyUnattended) == "true"
	a.HeldReason, a.HeldSince, a.HoldOverdue = str(KeyHeldReason), str(KeyHeldSince), str(KeyOverdue) == "true"
	a.ReviewOwed = str(KeyOwed) == "true"
	a.Followups, err = followups(m)
	return err
}
