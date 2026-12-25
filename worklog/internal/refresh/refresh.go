// Package refresh reconciles the work-item records with GitHub, Linear, beadwork and rex (ADR 0003,
// ADR 0021, spec §6 and §11): it moves a record only where the evidence proves the move, and
// says why it left every other record it checked as it was.
//
// Refresh runs in two steps, so nothing outside the vault runs under its lock:
// [Reconciler.Gather] reads the records and asks gh and rex about them (the publisher takes the
// lock once per run, before its first push, to record the run's branch names on the record), and
// [Plan.Apply], inside a record mutation, applies what the evidence proved to the records as they
// then are, skipping one that changed meanwhile. It reads no bucket and no day's note: a record
// is one work item, whatever the day (ADR 0021).
//
// The evidence, per record that is not DONE or DROPPED:
//
//   - rex, for every record with a pane: `blocked` is set while the pane's agent waits at a
//     prompt and dropped once it does not or is gone, and only a change is written. The pane of a
//     refused publish whose tab is closed is dropped (panes.go).
//   - GitHub, for a record with a ref to an issue or PR: a merged PR is
//     DONE; an issue closed as completed is DONE, with the commit or PR that closed it; one
//     closed as not planned or as a duplicate is DROPPED. An open one, a PR closed unmerged or
//     an issue closed with no reason proves nothing. A WAITING item completes too, since what
//     it waited on is done: the merged PR, or what closed the issue, is its summary (§4.3).
//   - Linear, for a record whose ref is a Linear issue (ADR 0013): an issue in a
//     workflow state of type completed is DONE, canceled or duplicate DROPPED, the summary
//     naming that Linear state; any other state proves nothing. A Linear failure, or a
//     workspace with no key, skips the item with why.
//   - beadwork, for a record whose ref is a private task (ADR 0017): a task
//     closed is DONE, the summary naming beadwork's state; an open one proves nothing. The other
//     way round, Gather closes a DONE item's task when it is still open, once (the next refresh
//     finds it closed), with a reason naming the item; a DROPPED item's task stays open. A bw
//     failure is a warning ([Plan.Warnings]) naming the task, and fails no other step.
//   - batches, for a record of kind `batch` with members (ADR 0023): once every member is DONE
//     or DROPPED (after this refresh's own moves), the batch moves to DONE (DROPPED when every
//     member is DROPPED), closing its tab and removing its checkout in the same refresh. A batch
//     with any open member, or with none, stays open.
//   - the report, for an IN_PROGRESS record with a `ws` whose harness is sandboxed (ADR 0025): the
//     worker's `.quartermaster/report.json`, read from the checkout's working directory as hostile
//     input (report.go). A WAITING report moves the record with its sanitised summary; an IN_REVIEW
//     one marks it `publish: awaiting` for the publisher, or `publish: review` while a project's
//     reviewer judges it (review.go); one that fails a check, or was applied already (its hash is
//     the record's `report`), is skipped with why. It outranks the rex check. A record WAITING
//     because its report was refused ([ReportRefusedPrefix]) is read too, and moves on once the
//     report passes; so is one WAITING on its worker's own `question:` or `stuck:` report, once
//     the worker writes another summary or an IN_REVIEW report.
//   - rex, for an IN_PROGRESS record with a dispatch marker (`pane` and `ws`), which no transition has moved
//     since its dispatch: its pane gone, or no agent in it, is a worker that exited, and the
//     item goes to WAITING, never DONE. A fresh dispatch's agent idle or done while still bearing
//     the name the dispatch gave it stopped without moving its item: it goes to WAITING with
//     [StalledPrefix], for attention to list, naming why its report was refused when it left one
//     that failed a check. A working or renamed agent, and a session's, move nothing.
//   - rex, for a TODO record with a pane and no ws (from a send): its pane gone from rex drops
//     `pane` while keeping the record TODO, so bosun can pick it. A pane rex still lists is kept
//     whatever its agent's status; a rex read failure leaves it too, with a skipped reason.
//   - rex, for a record of kind `send` with a pane, whose summary does not say it is acked: the
//     agent it was sent to, once settled, has replied when its output after the record's
//     prompt holds GitHub links; the summary becomes `acked: <links>`, and later links are
//     added to it. Its state stays: only GitHub proves the work done, and when it does, the
//     record is DONE and its status **done**. A `send` record with no pane is not sent yet.
//
// A further step reads no record's ref but each configured project's trackers: records of kind
// `triage` keep the project's triage candidates (ADR 0018), and move to DONE once their issue
// leaves triage (see triage.go). A tracker that cannot be listed is a warning, never a failure.
//
// One step writes outside the vault, for a record whose marker is a fresh dispatch's (`pane` and
// `ws`) that is DONE or DROPPED, or that this refresh moves there: when its pane's agent is idle
// or done and still bearing the name the dispatch gave it, or no agent runs in the pane, Gather
// closes the pane's tab, and once the tab is closed or gone removes the checkout; Apply moves
// the record and drops `pane` and `ws`, in one mutation. A pane already gone just loses `pane`.
// A running agent keeps its tab, and its checkout with it, for a later refresh, and a renamed one
// keeps its tab: renaming it is how the developer keeps one. A session send's pane, with no
// `ws`, is never closed. A jj workspace is snapshotted, forgotten in its project and deleted; a
// git worktree is removed, never forced, so a dirty one stays. A checkout already gone is
// forgotten, or pruned. A removal that fails keeps `ws` for a later refresh to retry. The
// checkout's issue-<N> branch is never deleted.
//
// Like every package but main, this one reads neither the environment nor the cwd: the tracker, jj and
// git come in as a tracker.Tracker and Runners, rex as a rex.Client, and the projects' checkouts from the
// configuration.
package refresh

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/firefly-engineering/quartermaster/internal/rex"
	"github.com/firefly-engineering/quartermaster/internal/tracker"
	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/dispatch"
	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
	"github.com/firefly-engineering/quartermaster/worklog/internal/sandbox"
	"github.com/firefly-engineering/quartermaster/worklog/internal/trust"
)

// Reconciler gathers the evidence for a refresh.
type Reconciler struct {
	Tracker  tracker.Tracker // reads the issues and PRs the note links; nil is no tracker
	Rex      rex.Client      // calls rex
	JJ, Git  Runner          // run jj and git, to remove a finished fresh checkout
	GH       Runner          // runs gh, to read the rate-limit budget and to publish; nil reads none and publishes nothing
	Projects config.Projects // where that checkout's project is, and which tracker each lists its triage from
	// TrustFiles are the settings files a fresh dispatch may have trusted its checkout in (package
	// trust): removing the checkout drops it from them.
	TrustFiles []string
	// SandboxDir is the worklog's sandbox state (package sandbox): removing a checkout removes its
	// run's policy and GC root there. "" has none.
	SandboxDir string
	// SandboxAgents is playpen's agent state directories (sandbox.Playpen.Agents): removing a
	// checkout drops it from its agy profiles' trusted folders there. "" has none.
	SandboxAgents string
	// Harnesses are the configured harnesses, by name: a record whose harness sets a sandbox has
	// its worker's report file read (report.go).
	Harnesses map[string]config.Harness
	// Publish is a project's publisher gates (config.PublishFor): a sandboxed run's reported
	// changes are published (publish.go). Nil publishes nothing: they wait, awaiting.
	Publish func(repo string) config.Publish
	// Format runs a project's formatter, argv, in dir, for the publisher; nil runs none, and a
	// project that names one has its changes refused.
	Format func(ctx context.Context, dir string, argv []string) error
	// Store and Date are used by the publisher to record a run's branch names on its record in
	// one engine mutation before the first push (publish.go). Both are required when Publish is
	// set.
	Store *record.Store
	Date  string
	// PublisherDir holds the publisher's own jj repositories, one per git project,
	// <PublisherDir>/<owner>/<repo>, over the checkout's git store (publisher.go). "" has none,
	// and a git project's run waits, awaiting.
	PublisherDir string
	// Review dispatches the reviewer of a run whose project sets publish.review
	// (dispatch.Dispatcher.Review) and returns its pane; nil dispatches none, and such a run
	// waits, awaiting.
	Review func(ctx context.Context, r dispatch.ReviewRun) (string, error)

	// Sources are the trackers a project's triage candidates are listed from (see triage.go): a
	// Router used for its three sides only, as its own Triage refuses. A nil side is a tracker
	// that is not available.
	Sources tracker.Router
	// Filer files the issues of a sandboxed worker's follow-ups (followup.go); nil files them
	// on GitHub through GH.
	Filer tracker.Filer
	// Watch reads the records' GitHub issues by what changed (watch.go); nil reads each through
	// Tracker.
	Watch *Watch
}

// Applied is one change refresh made to the note.
type Applied struct {
	Item    string   `json:"item" jsonschema:"the record's id"`
	Ref     string   `json:"ref,omitempty" jsonschema:"its issue or PR, owner/repo#N or <workspace>/<TEAM>-<N>"`
	From    string   `json:"from" jsonschema:"the state it was in"`
	To      string   `json:"to" jsonschema:"the state it is in; the same as from for a reply"`
	Summary string   `json:"summary,omitempty" jsonschema:"the evidence, written as its summary, its URLs moved to pr and links"`
	Status  string   `json:"status,omitempty" jsonschema:"an item sent to another repo: the status its reply set"`
	Links   []string `json:"links,omitempty" jsonschema:"an item sent to another repo: the links from its reply added to its line"`
	Task    string   `json:"task,omitempty" jsonschema:"a DONE item whose private task (ADR 0017) was open: the task closed, as beadwork:owner/repo/<task>"`
	Pane    string   `json:"pane,omitempty" jsonschema:"a finished fresh dispatch, or a TODO record whose send pane is gone: the pane dropped from its marker"`
	Tab     string   `json:"tab,omitempty" jsonschema:"a finished fresh dispatch: the tab closed with it; absent when it was gone already"`
	// Workspace is set with Pane, or alone for a record whose tab was closed already.
	Workspace string   `json:"ws,omitempty" jsonschema:"a finished fresh dispatch whose tab is closed: the checkout removed, or found gone, and dropped from its marker"`
	PR        string   `json:"pr,omitempty" jsonschema:"an open record with no pr: the pull request its summary links, set as its pr"`
	Report    string   `json:"report,omitempty" jsonschema:"a sandboxed worker's report applied: its content hash, kept on the record"`
	Publish   string   `json:"publish,omitempty" jsonschema:"a sandboxed worker's IN_REVIEW report: awaiting, its changes wait to be published; review, they wait on the reviewer's verdict (publish.review); held, the signing agent could not sign so the publish waits; published, the publisher pushed them and opened the PRs; refused, a gate refused them"`
	Branches  []string `json:"branches,omitempty" jsonschema:"a sandboxed run published: the branches pushed, bottom of the stack first"`
	Forced    []string `json:"forced,omitempty" jsonschema:"a sandboxed run published with --force: the gates passed by force"`
	Blocked   string   `json:"blocked,omitempty" jsonschema:"blocked or unblocked: its pane's agent now waits at a prompt, or no longer does"`
	Followups []string `json:"followups,omitempty" jsonschema:"a sandboxed worker's follow-ups filed as issues: their URLs"`
}

// Skipped is a work item refresh checked and left as it was.
type Skipped struct {
	Item   string `json:"item" jsonschema:"the record's id"`
	Ref    string `json:"ref,omitempty" jsonschema:"its issue or PR, owner/repo#N or <workspace>/<TEAM>-<N>"`
	Reason string `json:"reason" jsonschema:"why it was left as it is: what each check found"`
}

// Held is a sandboxed run whose publish refresh held for the signing agent (spec §9.2): nothing
// was pushed and the next refresh tries again.
type Held struct {
	Item   string `json:"item" jsonschema:"the record's id"`
	Ref    string `json:"ref,omitempty" jsonschema:"its issue or PR, owner/repo#N or <workspace>/<TEAM>-<N>"`
	Reason string `json:"reason" jsonschema:"why the publish was held: the signing agent's own line"`
}

// Plan is the evidence gathered from one read of the records: the changes it proves, and the
// records it proves nothing about.
type Plan struct {
	moves    []move
	skipped  []Skipped
	held     []Held
	warnings []string
	panes    []paneOp   // what records say of their panes (panes.go), changed after the moves
	triage   []triageOp // the triage records' changes (triage.go), made after the moves
	followed []followOp // follow-ups retried (followup.go), made after the moves
	watch    watched    // what was read of GitHub, kept by KeepRead (watch.go)
}

// Held returns the sandboxed runs whose publish Gather held for the signing agent, in record-id
// order.
func (p Plan) Held() []Held {
	return slices.Clone(p.held)
}

func (p *Plan) recordHeld(m move) {
	if m.pub != nil && m.pub.held != "" {
		p.held = append(p.held, Held{Item: m.Item, Ref: m.Ref, Reason: m.pub.held})
	}
}

// Warnings returns the findings Gather made that are not about one record's move, one line each:
// a private task (ADR 0017) of a DONE record that bw would not read or close, or a trust file that
// still names a checkout it removed. It forgets them.
func (p *Plan) Warnings() []string {
	w := p.warnings
	p.warnings = nil
	return w
}

// move is one proven change: a transition, a sent status (Applied.Status), or both. A reply
// is a status with no transition: state is from. So is a closed dispatch tab (Applied.Pane).
// It carries what Gather read of the record, which Apply checks again before it writes.
type move struct {
	Applied
	from      note.State
	state     note.State // the state it moves to
	kind      record.Kind
	summary   string        // the record's summary when read, which an acked status builds on
	ack       string        // the summary an acked status writes
	wasStatus string        // the sent status when read, which Status replaces
	pane, ws  string        // the marker when read
	rep       *reportApply  // a sandboxed worker's report applied (report.go); nil for any other move
	pub       *publishApply // a sandboxed run's changes published or refused (publish.go); nil for any other move
	// resumeSummary is the fallback summary for a WAITING record whose report is read again
	// (refused, or waiting on a worker's question: or stuck:): when non-empty, Apply moves it back
	// to IN_PROGRESS, which from already names, before the rest of the move applies.
	resumeSummary string
	// followups are those of the report applied (followup.go).
	followups []record.Followup
}

// gatherer is one Gather's state: what it asked once and reuses.
type gatherer struct {
	Reconciler
	refs       map[note.Ref]evidence
	members    map[string][]*record.Record // a batch's members, by the batch's id
	agentList  []agent
	agentsErr  error
	agentsRead bool
	watched    watched
}

// Gather asks GitHub and rex about every record of recs that is not DONE or DROPPED, in the
// order given, and returns what the answers prove. recs is every record of the vault: the
// triage step looks a candidate's ref up among them. A DONE or DROPPED record's finished fresh
// dispatch has its tab closed here, then its checkout removed, and its pane and ws dropped by
// Apply; so does a record the plan moves to DONE or DROPPED.
func (r Reconciler) Gather(ctx context.Context, recs []*record.Record) Plan {
	members := map[string][]*record.Record{}
	g := &gatherer{Reconciler: r, refs: map[note.Ref]evidence{}, members: members}
	p := Plan{}
	recs = g.retryFollowups(ctx, &p, recs)
	if g.Watch != nil {
		var warnings []string
		g.watched, warnings = g.Watch.read(ctx, recs)
		p.watch, p.warnings = g.watched, append(p.warnings, warnings...)
	}
	var batches, triagePanes []*record.Record
	for _, rec := range recs {
		if rec.Batch != "" {
			members[rec.Batch] = append(members[rec.Batch], rec)
		}
		switch rec.Kind {
		case record.KindAction, record.KindRitual, record.KindEvent, record.KindDecision:
			continue // the user's, or a view of a check: no ref to read, no worker
		case record.KindBatch:
			batches = append(batches, rec) // checked after members so their moves count in the same pass
			continue
		}
		// A triage record of a tracked ref is the triage step's, which closes it with the reason
		// its issue left triage. A TODO one with a send's pane still checks rex once triage has
		// decided whether it stays open.
		if rec.Kind == record.KindTriage && g.triaged() && g.covered(rec.Repo, rec.Ref) {
			if rec.State == note.Todo && rec.Pane != "" && rec.WS == "" {
				triagePanes = append(triagePanes, rec)
			}
			continue
		}
		g.item(ctx, &p, rec)
	}
	states := map[string]note.State{}
	for _, rec := range recs {
		states[rec.ID] = rec.State
	}
	for _, m := range p.moves {
		if m.state != 0 {
			states[m.Item] = m.state
		}
	}
	for _, rec := range batches {
		g.batch(ctx, &p, rec, members[rec.ID], states)
	}
	g.panes(ctx, recs, &p)
	g.sweepStaleBookmarks(ctx, recs, &p)
	g.triage(ctx, recs, &p)
	for _, rec := range triagePanes {
		if slices.ContainsFunc(p.triage, func(o triageOp) bool {
			return o.closing && strings.EqualFold(o.ref.String(), rec.Ref.String())
		}) {
			continue
		}
		if dropped, reason := g.todoPane(ctx, &p, rec); !dropped && reason != "" {
			p.skipped = append(p.skipped, Skipped{Item: rec.ID, Ref: rec.Ref.String(), Reason: reason})
		}
	}
	return p
}

// batch checks one batch record after its members (ADR 0023): once every member is DONE or
// DROPPED (at least one member), it moves to DONE (DROPPED when all are dropped) and releases
// its fresh dispatch's tab and checkout in the same refresh. Otherwise it stays open and runs
// the normal record checks (worker, IN_REVIEW tab close, PR backfill).
func (g *gatherer) batch(ctx context.Context, p *Plan, rec *record.Record, ms []*record.Record, states map[string]note.State) {
	from := rec.State
	if from == note.Done || from == note.Dropped {
		g.finished(ctx, p, rec)
		return
	}
	if len(ms) == 0 {
		g.item(ctx, p, rec)
		return
	}
	to, summary, open := batchOutcome(ms, func(r *record.Record) note.State { return states[r.ID] })
	if open > 0 {
		g.item(ctx, p, rec, fmt.Sprintf("%d of %d members still open", open, len(ms)))
		return
	}
	m := move{Applied: Applied{Item: rec.ID, From: from.String()}, from: from, kind: rec.Kind,
		summary: rec.Summary, pane: rec.Pane, ws: rec.WS}.transition(to, summary)
	if rec.WS != "" {
		var reason string
		if m, reason = g.release(ctx, p, m, rec); reason != "" {
			p.skipped = append(p.skipped, Skipped{Item: rec.ID, Reason: reason})
		}
	}
	p.moves = append(p.moves, m)
}

// batchOutcome judges a batch from its members' states: when open is 0 (and ms is non-empty),
// to is DROPPED if every member is DROPPED, else DONE, with a summary naming the outcome.
func batchOutcome(ms []*record.Record, stateOf func(*record.Record) note.State) (to note.State, summary string, open int) {
	var done, dropped int
	for _, m := range ms {
		switch stateOf(m) {
		case note.Done:
			done++
		case note.Dropped:
			dropped++
		default:
			open++
		}
	}
	if len(ms) == 0 || open > 0 {
		return 0, "", open
	}
	switch {
	case done == 0:
		return note.Dropped, "all members dropped", 0
	case dropped == 0:
		return note.Done, "all members done", 0
	default:
		return note.Done, fmt.Sprintf("all members finished (%d done, %d dropped)", done, dropped), 0
	}
}

// sentStatus is the status of a `send` record (spec §4.5): to send until a send records its
// pane, then sent, then acked once a reply's links are in its summary; "" for any other kind.
func sentStatus(r *record.Record) string {
	switch {
	case r.Kind != record.KindSend:
		return ""
	case strings.HasPrefix(r.Summary, ackedPrefix):
		return statusAcked
	case r.Pane == "":
		return statusToSend
	}
	return statusSent
}

// item checks one record: GitHub first, as the strongest evidence, then its worker, then a
// reply. The first that proves a change wins.
func (g *gatherer) item(ctx context.Context, p *Plan, rec *record.Record, extraReasons ...string) {
	from := rec.State
	if from == note.Done || from == note.Dropped {
		if from == note.Done {
			g.closeTask(ctx, p, rec)
		}
		g.finished(ctx, p, rec)
		return
	}
	status := sentStatus(rec)
	m := move{Applied: Applied{Item: rec.ID, From: from.String()}, from: from, kind: rec.Kind,
		summary: rec.Summary, pane: rec.Pane, ws: rec.WS}
	if rec.Ref != (note.Ref{}) {
		m.Ref = rec.Ref.String()
	}
	if from == note.InReview && rec.PR == "" {
		// The worker linked its PR in the summary only: any change refresh makes sets it as the
		// record's pr, and a record it leaves gets a change of its own.
		m.PR = rec.SummaryPR()
	}
	reasons := append([]string(nil), extraReasons...)
	checked := len(extraReasons) > 0
	if rec.Ref != (note.Ref{}) {
		checked = true
		e := g.github(ctx, rec.Ref)
		if e.to != 0 { // DONE or DROPPED, both legal from any open state with a summary
			m = m.transition(e.to, e.summary)
			if e.to == note.Done && status != "" {
				m.wasStatus, m.Status = status, statusDone // GitHub proves the ask done
			}
			if rec.WS != "" {
				// A fresh dispatch's worker is done with it: close its tab and remove its
				// checkout in this refresh, where its guards allow.
				var reason string
				if m, reason = g.release(ctx, p, m, rec); reason != "" {
					p.skipped = append(p.skipped, Skipped{Item: rec.ID, Ref: m.Ref, Reason: reason})
				}
			}
			p.moves = append(p.moves, m)
			return
		}
		reasons = append(reasons, e.reason)
	}
	awaiting, refused := false, ""
	// A sandboxed worker has no worklog tool: it says it is done, or stuck, in its report file,
	// which outranks its exiting.
	if g.reports(rec) {
		checked = true
		r := g.readNewReport(ctx, rec)
		if reportWasRefused(rec) {
			// Whatever is planned now starts from IN_PROGRESS, as the report's first read did.
			resumed := m
			resumed.from, resumed.resumeSummary = note.InProgress, "its report passes now"
			switch {
			case r.reason == "":
				m = resumed
			case r.refused && refusedSummary(r.reason, rec.Pane) != rec.Summary:
				p.moves = append(p.moves, resumed.transition(note.Waiting, refusedSummary(r.reason, rec.Pane)))
				return
			}
		} else if reportWaiting(rec) {
			switch {
			case r.reason == "":
				// A worker answered in its pane reports from IN_PROGRESS, as the report's first read did.
				m.from, m.resumeSummary = note.InProgress, "report received"
			case r.refused && rec.Pane != "":
				// An answered worker that idled on a bad report surfaces why, and reportWasRefused keeps reading it.
				if waiting, _ := g.worker(ctx, rec.Pane, rec.WS); strings.HasPrefix(waiting, StalledPrefix) {
					resumed := m
					resumed.from, resumed.resumeSummary = note.InProgress, "report received"
					p.moves = append(p.moves, resumed.transition(note.Waiting, refusedSummary(r.reason, rec.Pane)))
					return
				}
			}
		}
		if r.reason == "" {
			m = reportMove(m, rec, r.rep)
			if len(r.rep.Followups) > 0 {
				m.followups = g.followUps(ctx, p, rec, r.rep)
				with := rec.Clone()
				with.Followups = mergeFollowups(rec.Followups, m.followups)
				rec = with
			}
			if r.rep.State == ReportInReview && g.Publish != nil {
				var reason string
				if m, reason = g.publishMove(ctx, m, rec, r.rep.Changes, "refresh", false); reason != "" {
					p.recordHeld(m)
					p.skipped = append(p.skipped, Skipped{Item: rec.ID, Ref: m.Ref, Reason: reason})
					if m.pub.stale {
						return
					}
				}
			}
			p.moves = append(p.moves, m)
			return
		}
		reasons = append(reasons, r.reason)
		if r.refused {
			refused = r.reason
		}
		// A worker that reported its changes ready has stopped on purpose: its idling is no stall.
		awaiting = rec.AwaitsPublisher()
		if awaiting && g.Publish != nil {
			// Applied by an earlier refresh, its report waits on the publisher: read it again.
			if r = g.readReport(ctx, rec.WS, ""); r.reason != "" {
				reasons = append(reasons, "not published: "+r.reason)
			} else if r.rep.Hash != rec.Report || r.rep.State != ReportInReview {
				reasons = append(reasons, "not published: the report changed since it was applied")
			} else {
				pm, reason := g.publishMove(ctx, m, rec, r.rep.Changes, "refresh", false)
				p.recordHeld(pm)
				if !pm.pub.stale && (pm.pub.publish != rec.Publish || (pm.pub.summary != "" && pm.pub.summary != rec.Summary)) {
					p.moves = append(p.moves, pm)
				}
				if reason == "" {
					return
				}
				reasons = append(reasons, reason)
			}
		}
	}
	// Only a fresh dispatch's worker (ws) exiting moves its record: a session's pane, recorded by
	// a send, is the user's agent, and its leaving says nothing of the record.
	if rec.Pane != "" && rec.WS != "" && from == note.InProgress && !awaiting {
		checked = true
		waiting, reason := g.worker(ctx, rec.Pane, rec.WS)
		if waiting != "" {
			// An idle worker that left a refused report is not silent: say why it was refused.
			if refused != "" && strings.HasPrefix(waiting, StalledPrefix) {
				waiting = refusedSummary(refused, rec.Pane)
			}
			p.moves = append(p.moves, m.transition(note.Waiting, waiting))
			return
		}
		reasons = append(reasons, reason)
	}
	// An IN_REVIEW record's worker has nothing left to do once its PR is up: its tab closes, and
	// its checkout stays for unblock to reuse.
	if rec.Pane != "" && rec.WS != "" && from == note.InReview {
		checked = true
		c := m
		c.To, c.state, c.Pane = from.String(), from, rec.Pane
		var reason string
		if c.Tab, reason = g.closeTab(ctx, c.Pane, rec.WS); reason == "" {
			p.moves = append(p.moves, c)
			return
		}
		reasons = append(reasons, reason)
	}
	// A TODO record with a pane and no ws was prompted by a send (spec §9.1). Once rex no longer
	// lists the pane, drop it so bosun can pick the record; a live pane is kept, whatever its
	// agent's status.
	if dropped, reason := g.todoPane(ctx, p, rec); dropped {
		return
	} else if reason != "" {
		checked = true
		reasons = append(reasons, reason)
	}
	if rec.Kind == record.KindSend {
		checked = true
		switch status {
		case statusSent, statusAcked:
			// The links the record has already, in its summary or as its own issue, are not news.
			had := strings.Join(append([]string{rec.Summary}, rec.Links...), " ")
			if rec.Ref != (note.Ref{}) {
				had += " " + rec.Ref.URL()
			}
			links, reason := g.reply(ctx, rec.ID, rec.Pane, had)
			if len(links) > 0 {
				m = m.transition(from, "")
				m.wasStatus, m.Status, m.Links = status, statusAcked, links
				m.ack = ackedPrefix + strings.Join(links, ", ")
				if status == statusAcked {
					m.ack = rec.Summary + ", " + strings.Join(links, ", ")
				}
				p.moves = append(p.moves, m)
				return
			}
			reasons = append(reasons, reason)
		case statusToSend:
			reasons = append(reasons, "not sent yet")
		}
	}
	if m.PR != "" {
		m.To, m.state = from.String(), from
		p.moves = append(p.moves, m)
		return
	}
	if checked {
		p.skipped = append(p.skipped, Skipped{Item: rec.ID, Ref: m.Ref, Reason: strings.Join(reasons, "; ")})
	}
}

// todoPane checks a TODO record with a send's pane and no ws (spec §9.1): once rex no longer
// lists the pane, it plans dropping it while keeping the record TODO and returns true; otherwise
// it returns why the pane stayed ("" when the record has no such pane).
func (g *gatherer) todoPane(ctx context.Context, p *Plan, rec *record.Record) (dropped bool, reason string) {
	if rec.Pane == "" || rec.WS != "" || rec.State != note.Todo {
		return false, ""
	}
	gone, reason := g.paneGone(ctx, rec.Pane)
	if gone {
		m := move{Applied: Applied{Item: rec.ID, From: rec.State.String(), To: rec.State.String(), Pane: rec.Pane},
			from: rec.State, state: rec.State, kind: rec.Kind, summary: rec.Summary, pane: rec.Pane, ws: rec.WS}
		if rec.Ref != (note.Ref{}) {
			m.Ref = rec.Ref.String()
		}
		p.moves = append(p.moves, m)
		return true, ""
	}
	return false, reason
}

// finished releases the fresh dispatch of a DONE or DROPPED record, when its worker is done
// with it (see release). A record with no ws is not a fresh dispatch's, so its pane is never
// closed.
func (g *gatherer) finished(ctx context.Context, p *Plan, rec *record.Record) {
	if rec.WS == "" {
		return
	}
	from := rec.State
	m := move{Applied: Applied{Item: rec.ID, From: from.String(), To: from.String()}, from: from, state: from,
		kind: rec.Kind, pane: rec.Pane, ws: rec.WS}
	if rec.Ref != (note.Ref{}) {
		m.Ref = rec.Ref.String()
	}
	m, reason := g.release(ctx, p, m, rec)
	if reason != "" {
		p.skipped = append(p.skipped, Skipped{Item: rec.ID, Ref: m.Ref, Reason: reason})
	}
	if m.Pane == "" && m.Workspace == "" {
		return
	}
	p.moves = append(p.moves, m)
}

// release closes the tab of rec's fresh dispatch and, once the tab is closed or gone, removes its
// checkout, and plans dropping what it released from the record: m's Pane, then its Workspace. A
// guard or a failure that stops it is returned as the reason, and what comes after it is left for
// a later refresh. A trust file that could not be edited is a warning: the checkout is gone all the
// same. rec has a ws.
func (g *gatherer) release(ctx context.Context, p *Plan, m move, rec *record.Record) (move, string) {
	if rec.Pane != "" {
		tab, reason := g.closeTab(ctx, rec.Pane, rec.WS)
		if reason != "" {
			return m, reason
		}
		m.Pane, m.Tab = rec.Pane, tab
	}
	if reason := g.removeCheckout(ctx, rec.WS); reason != "" {
		return m, reason
	}
	m.Workspace = rec.WS
	if g.SandboxDir != "" {
		owner, repo, name := dispatch.SplitCheckout(rec.WS)
		if g.SandboxAgents != "" {
			if err := sandbox.Untrust(g.SandboxAgents, g.SandboxDir, owner+"/"+repo, name, rec.WS); err != nil {
				p.warnings = append(p.warnings, fmt.Sprintf("%s: its checkout %s is removed but still trusted by its agy profile: %v; remove it there by hand", rec.ID, rec.WS, err))
			}
		}
		if err := sandbox.Remove(g.SandboxDir, owner+"/"+repo, name); err != nil {
			p.warnings = append(p.warnings, fmt.Sprintf("%s: its checkout %s is removed but not its sandbox's policy: %v; remove it by hand", rec.ID, rec.WS, err))
		}
	}
	for _, f := range g.TrustFiles {
		if err := trust.Remove(f, rec.WS); err != nil {
			p.warnings = append(p.warnings, fmt.Sprintf("%s: its checkout %s is removed but still trusted: %v; remove it there by hand", rec.ID, rec.WS, err))
		}
	}
	return m, ""
}

// closeTask closes the private task (ADR 0017) of a DONE record whose ref is one, when it is still
// open, with a reason naming the record. Gather runs it, as it closes a tab, so it happens once: the
// next refresh finds the task closed. A task bw would not read or close is a warning naming it,
// and the record's other changes stand. A record moved to DONE by this refresh has its task closed
// already, since that is the evidence; a DROPPED record's task stays open.
func (g *gatherer) closeTask(ctx context.Context, p *Plan, rec *record.Record) {
	ref := rec.Ref
	if !ref.Beadwork() {
		return
	}
	warn := func(what string, err error) {
		p.warnings = append(p.warnings, fmt.Sprintf("%s: %s is DONE but its private task %s: %v", ref, rec.ID, what, err))
	}
	if g.Tracker == nil {
		warn("could not be read", errors.New("tracker: not available"))
		return
	}
	is, err := g.Tracker.Issue(ctx, ref)
	if err != nil {
		warn("could not be read", err)
		return
	}
	if is.State != tracker.Open {
		return
	}
	if err := g.Tracker.SetState(ctx, ref, tracker.Closed, tracker.Reason("worklog record "+rec.ID+" is DONE")); err != nil {
		warn("could not be closed", err)
		return
	}
	done := note.Done
	p.moves = append(p.moves, move{Applied: Applied{Item: rec.ID, Ref: ref.String(), From: done.String(), To: done.String(), Task: ref.String()},
		from: done, state: done, kind: rec.Kind})
}

// transition is m as a transition to state s with summary.
func (m move) transition(s note.State, summary string) move {
	m.To, m.state, m.Summary = s.String(), s, summary
	return m
}

// Apply applies the plan in tx, the records as they are now, one change at a time and in the
// order of the plan. A change to a record that is gone, or whose state, ref, marker or sent
// status changed since the plan's read, is skipped. date, YYYY-MM-DD, is the close date a move to
// DONE or DROPPED writes and the creation date of a new triage record. It returns what it
// applied, and every record it skipped, the plan's included.
func (p Plan) Apply(tx *record.Tx, date string) (applied []Applied, skipped []Skipped, err error) {
	skipped = append(skipped, p.skipped...)
	for _, m := range p.moves {
		if err := m.apply(tx, date); err != nil {
			skipped = append(skipped, Skipped{Item: m.Item, Ref: m.Ref, Reason: err.Error()})
			continue
		}
		a := m.Applied
		for _, f := range m.followups {
			if f.URL != "" {
				a.Followups = append(a.Followups, f.URL)
			}
		}
		applied = append(applied, a)
	}
	a, s, err := p.applyPanes(tx)
	applied, skipped = append(applied, a...), append(skipped, s...)
	if err != nil {
		return applied, skipped, err
	}
	a, s, err = p.applyFollowups(tx)
	applied, skipped = append(applied, a...), append(skipped, s...)
	if err != nil {
		return applied, skipped, err
	}
	a, s, err = p.applyTriage(tx, date)
	return append(applied, a...), append(skipped, s...), err
}

// apply makes m's change in tx, after checking the record still reads as it did.
func (m move) apply(tx *record.Tx, date string) error {
	r, err := tx.Get(m.Item)
	if errors.Is(err, record.ErrNotFound) {
		return errors.New("it is gone since refresh read it")
	}
	if err != nil {
		return err
	}
	was := m.from
	if m.resumeSummary != "" {
		was = note.Waiting
	}
	if r.State != was {
		return fmt.Errorf("it moved from %s to %s since refresh read it", was, r.State)
	}
	if m.Ref != "" && r.Ref.String() != m.Ref {
		return fmt.Errorf("its ref changed from %s since refresh read it", m.Ref)
	}
	if m.Status != "" && sentStatus(r) != m.wasStatus {
		return fmt.Errorf("its status changed from %s to %s since refresh read it", m.wasStatus, sentStatus(r))
	}
	if m.Task != "" {
		return nil // the task was closed when the plan was made; the record stays as it is
	}
	if m.Workspace != "" && r.WS != m.Workspace {
		return fmt.Errorf("it no longer records ws %s", m.Workspace)
	}
	if m.Pane != "" && r.Pane != m.Pane {
		return fmt.Errorf("it no longer records pane %s", m.Pane)
	}
	if m.Workspace == "" && r.WS != m.ws || m.Pane == "" && r.Pane != m.pane {
		return fmt.Errorf("its marker changed since refresh read it")
	}
	if m.kind == record.KindBatch && m.state != m.from && (m.state == note.Done || m.state == note.Dropped) {
		ms, err := tx.List(record.InBatch(r.ID))
		if err != nil {
			return err
		}
		to, _, open := batchOutcome(ms, func(r *record.Record) note.State { return r.State })
		if len(ms) == 0 || open > 0 || to != m.state {
			return errors.New("its members changed since refresh read it")
		}
	}
	if m.rep != nil && r.Report != m.rep.was {
		return errors.New("its report changed since refresh read it")
	}
	if m.pub != nil && m.rep == nil {
		if r.Report != m.pub.report {
			return errors.New("its report changed since refresh read it")
		}
		if r.Publish != m.pub.was {
			return errors.New("its publish state changed since refresh read it")
		}
	}
	if m.pub != nil && m.pub.pr != "" {
		r.PR = m.pub.pr // before the moves, which keep the pr out of the links
	}
	if m.resumeSummary != "" {
		if r.Summary != m.summary {
			return errors.New("its summary changed since refresh read it")
		}
		// The summary stands where the move brings none: it must not stay the old WAITING one.
		if err := r.Move(note.InProgress, m.resumeSummary, date); err != nil {
			return err
		}
	}
	if m.pub != nil && m.from == note.Waiting && m.state == note.InReview {
		// A refused run the developer published: unblocked, then in review.
		if err := r.Move(note.InProgress, m.Summary, date); err != nil {
			return err
		}
	}
	if m.state != m.from {
		if err := r.Move(m.state, m.Summary, date); err != nil {
			return err
		}
	}
	if m.ack != "" {
		// A reply adds to what the record linked already.
		had := r.Links
		r.SetSummary(m.ack)
		for _, l := range r.Links {
			if !slices.Contains(had, l) {
				had = append(had, l)
			}
		}
		r.Links = had
	}
	if m.Workspace != "" {
		r.WS = ""
	}
	if m.Pane != "" {
		r.Pane = ""
	}
	if m.PR != "" && r.PR == "" {
		r.PR = m.PR
	}
	if m.rep != nil {
		r.Report = m.rep.hash
		r.Publish = ""
		if m.rep.awaiting {
			r.Publish = record.PublishAwaiting
			if m.Summary != "" {
				r.SetSummary(m.Summary)
			}
		}
	}
	if m.pub != nil {
		r.Publish = m.pub.publish
		if len(m.pub.branches) > 0 {
			r.Branches = mergeBranches(r.Branches, m.pub.branches)
		}
		if m.pub.pane != "" {
			r.Pane = m.pub.pane
		}
		if m.pub.summary != "" {
			r.Summary = m.pub.summary
		}
		if m.pub.ok {
			r.Forced = m.pub.forced
		}
	}
	r.Followups = mergeFollowups(r.Followups, m.followups)
	return tx.Update(r)
}
