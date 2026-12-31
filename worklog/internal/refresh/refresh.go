// Package refresh reconciles the work-item records with GitHub, Linear, Jira, beadwork and rex (ADR 0003,
// ADR 0011, ADR 0021, spec §6, §7.2 and §11): it moves a record only where the evidence proves
// the move, and says why it left every other record it checked as it was.
//
// Refresh runs in two steps, so nothing outside the vault runs under its lock:
// [Reconciler.Gather] reads the records and asks gh and rex about them (reading only the GitHub
// issues that changed, watch.go, spec §7.2), and
// [Plan.Apply], inside a record mutation, applies what the evidence proved to the records as they
// then are, skipping one that changed meanwhile. A record's run is not the plan's: package run
// settles it during Gather, and writes the record itself (ADR 0028); the plan only reports what
// it wrote (run.go).
// Refresh reads no bucket and no day's note: a record is one work item, whatever the day
// (ADR 0021).
//
// A record's pane is asked about on the rex server of the machine that has it, and its checkouts removed on
// theirs (ADR 0033). The records of a machine that does not answer are left as they are, whatever other
// evidence there is, and [Plan.Unanswered] names it (rex.go). Those of a machine the configuration lacks
// follow their issue or PR, and keep the pane and the checkout there, with a warning.
// The records of the projects of [Reconciler.Skip] are left as they are too, and nothing is asked about them.
//
// The evidence, per record that is not DONE or DROPPED:
//
//   - rex, for every record with a pane: `blocked` is set while the pane's agent waits at a
//     prompt and dropped once it does not or is gone, and only a change is written. panes.go also
//     tracks since when a sandboxed, unattended pane has reported `blocked` (blocked-panes.json)
//     against `[refresh] blocked_after`. The pane of a refused publish whose tab is closed is
//     dropped (panes.go).
//   - GitHub, for a record with a ref to an issue or PR: a merged PR is
//     DONE; an issue closed as completed is DONE, with the commit or PR that closed it; one
//     closed as not planned or as a duplicate is DROPPED. An open one, a PR closed unmerged or
//     an issue closed with no reason proves nothing. A WAITING item completes too, since what
//     it waited on is done: the merged PR, or what closed the issue, is its summary (§4.3).
//   - Linear, for a record whose ref is a Linear issue (ADR 0013): an issue in a
//     workflow state of type completed is DONE, canceled or duplicate DROPPED, the summary
//     naming that Linear state; any other state proves nothing. A Linear failure, or a
//     workspace with no key, skips the item with why.
//   - Jira, for a record whose ref is a ticket (ADR 0034): a ticket in a done status is DONE, or
//     DROPPED when it was resolved as not done. An open one whose pull request merged is DONE too,
//     since nothing on GitHub closes a ticket. Refresh also moves the ticket on Jira to the status its
//     project names for that point of the work (jira.go).
//   - beadwork, for a record whose ref is a private task (ADR 0017): a task
//     closed is DONE, the summary naming beadwork's state; an open one proves nothing. The other
//     way round, Gather closes a DONE item's task when it is still open, once (the next refresh
//     finds it closed), with a reason naming the item; a DROPPED item's task stays open. A bw
//     failure is a warning ([Plan.Warnings]) naming the task, and fails no other step.
//   - batches, for a record of kind `batch` with members (ADR 0023): once every member is DONE
//     or DROPPED (after this refresh's own moves), the batch moves to DONE (DROPPED when every
//     member is DROPPED), closing its tab and removing its checkout in the same refresh. A batch
//     with any open member, or with none, stays open.
//   - the run, for an IN_PROGRESS record with a `ws` that is sandboxed (ADR 0025), which
//     package run settles: the worker's `.quartermaster/report.json`, read from the checkout's
//     working directory as hostile input. A WAITING report moves the record with its sanitised
//     summary; an IN_REVIEW one marks it `phase: awaiting` for the publisher, or `phase: review`
//     while a project's reviewer reads it; one that fails a check, or was applied already (its hash is
//     the record's `report`), is skipped with why. It outranks the rex check. A record WAITING
//     because its report was refused is read too, and moves on once the
//     report passes; so is one WAITING in phase question or stuck on its worker's own report, once
//     the worker writes another summary or an IN_REVIEW report; and so is one whose worker
//     stalled or exited, once the worker writes a report.
//     The environment of a WAITING or IN_REVIEW run with no agent's tab rests, a guest being stopped; the report of
//     a WAITING one that rested once it was read is not read again until something starts its environment.
//   - rex, for an IN_PROGRESS record with a dispatch marker (`pane` and `ws`), which no transition has moved
//     since its dispatch, which package run asks about too: its pane gone, or no agent in it, is a worker that exited, and the
//     item goes to WAITING, never DONE. A fresh dispatch's agent idle or done while still bearing
//     the name the dispatch gave it stopped without moving its item: it goes to WAITING with
//     a summary starting `stalled:`, for attention to list. Either stopped worker's summary names why its
//     report was refused when it left one that failed a check. A working or renamed agent, and a session's, move nothing.
//   - rex, for a TODO record with a pane and no ws (from a send): its pane gone from rex drops
//     `pane` while keeping the record TODO, so bosun can pick it. A pane rex still lists is kept
//     whatever its agent's status; a rex read failure leaves it too, with a skipped reason.
//   - rex, for a record of kind `send` with a pane: the
//     agent it was sent to, once settled, has replied when its output after the record's
//     prompt holds GitHub links; the record is marked `acked: true`, its summary becomes
//     `acked: <links>`, and later links are added to it. Its state stays: only GitHub proves the
//     work done, and when it does, the record is DONE and its status **done**. A `send` record
//     with no pane is not sent yet.
//
// A further step reads no record's ref but each configured project's trackers: records of kind
// `triage` keep the project's triage candidates (ADR 0018), and move to DONE once their issue
// leaves triage (see triage.go). A tracker that cannot be listed is a warning, never a failure.
//
// One step writes outside the vault, for a record whose marker is a fresh dispatch's (`pane` and
// `ws`) that is DONE or DROPPED, or that this refresh moves there: when its pane's agent is idle
// or done and still bearing the name the dispatch gave it, or no agent runs in the pane, Gather
// closes the pane's tab, and once the tab is closed or gone has package run remove the checkout;
// Apply moves the record and drops `pane` and `ws`, in one mutation. It also closes the tabs of
// reviewers and responders once their files are read (read.go), and the tabs of finished triages
// and replaced triage agents (ADR 0027). A pane already gone just loses `pane`. A running agent
// keeps its tab, and its checkout with it, for a later refresh, and a renamed one keeps its tab:
// renaming it is how the developer keeps one; kept.go (kept-tabs.json) reports `DONE`/`DROPPED`
// records whose tabs stay open for a working or blocked agent past `[refresh] kept_tab_after`. A
// session send's pane, with no `ws`, is never closed. A jj workspace is snapshotted, forgotten in
// its project and deleted; a git worktree is removed, never forced, so a dirty one stays. A
// checkout already gone is forgotten, or pruned. A removal that fails keeps `ws` for a later
// refresh to retry. The checkout's issue-<N> branch is never deleted. What an environment keeps of a run
// that no record accounts for, as the guest of a dispatch killed before its claim, is deleted, with a
// warning (spare.go).
//
// Like every package but main, this one reads neither the environment nor the cwd: the tracker, jj and
// git come in as a tracker.Tracker and Runners, rex as a rex.Client, and the projects' checkouts from the
// configuration.
package refresh

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/firefly-engineering/quartermaster/internal/rex"
	"github.com/firefly-engineering/quartermaster/internal/tracker"
	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/dispatch"
	"github.com/firefly-engineering/quartermaster/worklog/internal/engine"
	"github.com/firefly-engineering/quartermaster/worklog/internal/environment"
	"github.com/firefly-engineering/quartermaster/worklog/internal/machine"
	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
	"github.com/firefly-engineering/quartermaster/worklog/internal/run"
	"github.com/firefly-engineering/quartermaster/worklog/internal/trust"
)

// Reconciler gathers the evidence for a refresh.
type Reconciler struct {
	// Skip reports whether to leave project repo, owner/repo, alone: its records are left as they are, and
	// its triage candidates are not listed. nil leaves none alone.
	Skip    func(repo string) bool
	Tracker tracker.Tracker // reads the issues and PRs the note links; nil is no tracker
	Rex     rex.Client      // calls this machine's rex
	// Machines are the rex clients of the other configured machines, by their names. A record's pane is
	// looked for on its own machine's alone.
	Machines map[string]rex.Client
	// JJ and Git check a project's private tracker, and GH reads the rate-limit budget, as the default identity;
	// a nil GH reads none. A project's own programs (a run's, and a Jira run's per-branch pull request reads)
	// come from Run.Programs.
	JJ, Git, GH Runner
	Projects    config.Projects // where that checkout's project is, and which tracker each lists its triage from
	// TrustFiles are the settings files a fresh dispatch may have trusted its checkout in (package
	// trust): removing the checkout drops it from them.
	TrustFiles []string
	// Environment is where sandboxed runs work: removing a checkout removes what it keeps of the
	// checkout's run. Required, as run.Deps has it.
	Environment environment.Runs
	// Run is what only a sandboxed run's path from report to PR needs (package run).
	Run run.Settings
	// Models and Harnesses are the configured ones, whose names tell a triage's agent by its name
	// (triageAgents).
	Models    []config.Model
	Harnesses map[string]config.Harness

	// Sources are the trackers a project's triage candidates are listed from (see triage.go): a
	// Router used for its sides only, as its own Triage refuses. A nil side is a tracker
	// that is not available.
	Sources tracker.Router
	// Watch reads the records' GitHub issues by what changed (watch.go); nil reads each through
	// Tracker.
	Watch *Watch
	// KeptTabs tracks DONE or DROPPED records whose tabs stay open because their agents are
	// working or blocked (kept.go); nil reports none.
	KeptTabs *KeptTabs
	// BlockedPanes tracks since when each sandboxed, unattended record's pane has reported
	// blocked (panes.go); nil, or an empty Dir, keeps no time across refreshes, so such a pane is
	// marked blocked at once, as an attended one is.
	BlockedPanes *BlockedPanes
}

// Applied is one change refresh made to the note: what a run may write too, as package run reports
// it, and what only refresh does.
type Applied struct {
	run.Applied
	Status string   `json:"status,omitempty" jsonschema:"an item sent to another repo: the status its reply set"`
	Links  []string `json:"links,omitempty" jsonschema:"an item sent to another repo: the links from its reply added to its line"`
	Task   string   `json:"task,omitempty" jsonschema:"a DONE item whose private task (ADR 0017) was open: the task closed, as beadwork:owner/repo/<task>"`
	Ticket string   `json:"ticket,omitempty" jsonschema:"a Jira ticket: the status it was moved to, which its project's config names for this point of the work"`
	Pane   string   `json:"pane,omitempty" jsonschema:"a finished fresh dispatch or triage, or a TODO record whose send pane is gone: the pane dropped from its marker, or from its old panes"`
	Tab    string   `json:"tab,omitempty" jsonschema:"a finished fresh dispatch or triage: the tab closed with it; absent when it was gone already or is kept"`
	// Workspace is set with Pane, or alone for a record whose tab was closed already.
	Workspace string `json:"ws,omitempty" jsonschema:"a finished fresh dispatch whose tab is closed: the checkout removed, or found gone, and dropped from its marker"`
	Blocked   string `json:"blocked,omitempty" jsonschema:"blocked or unblocked: its pane's agent now waits at a prompt, or no longer does"`
	// Settled says the record's run wrote this, in a commit of its own, before the plan was applied.
	Settled bool `json:"-"`
}

// Skipped is a work item refresh checked and left as it was.
type Skipped struct {
	Item   string `json:"item" jsonschema:"the record's id"`
	Ref    string `json:"ref,omitempty" jsonschema:"its issue or PR, owner/repo#N, <workspace>/<TEAM>-<N> or jira:<site>/<KEY>-<N>"`
	Reason string `json:"reason" jsonschema:"why it was left as it is: what each check found"`
}

// Held is a sandboxed run whose publish refresh held for the signing agent (spec §9.2): nothing
// was pushed and the next refresh tries again.
type Held struct {
	Item   string `json:"item" jsonschema:"the record's id"`
	Ref    string `json:"ref,omitempty" jsonschema:"its issue or PR, owner/repo#N, <workspace>/<TEAM>-<N> or jira:<site>/<KEY>-<N>"`
	Reason string `json:"reason" jsonschema:"why the publish was held: the signing agent's own line"`
	Repo   string `json:"repo,omitempty" jsonschema:"the record's project, owner/repo; absent for a record with none"`
	Why    string `json:"why" jsonschema:"reason in plain words"`
	Since  string `json:"since" jsonschema:"when the hold began, YYYY-MM-DD HH:mm:ss, local time"`
	// Overdue is what bosun raises an event for (ADR 0018).
	Overdue bool `json:"overdue,omitempty" jsonschema:"the hold has lasted longer than [refresh] held_after, so it is the developer's to resolve"`
}

// Wait is a sandboxed run whose rework, response or rebase waits for its environment to be prepared for the
// project (spec §9.2), which only the developer does: each refresh tries again.
type Wait struct {
	Item        string `json:"item" jsonschema:"the record's id"`
	Ref         string `json:"ref,omitempty" jsonschema:"its issue or PR, owner/repo#N, <workspace>/<TEAM>-<N> or jira:<site>/<KEY>-<N>"`
	Repo        string `json:"repo" jsonschema:"the project, owner/repo"`
	Environment string `json:"environment" jsonschema:"the environment the run was claimed in, to prepare with worklog environment prepare <environment> <repo>, unless machine is there"`
	Machine     string `json:"machine,omitempty" jsonschema:"the machine the run is on, when that is another than the worklog's: it is what to prepare, with worklog environment prepare --machine <machine> <repo>"`
	Reason      string `json:"reason" jsonschema:"what it lacks, and what to do about it"`
}

// Started is a sandboxed run whose agent for a rework, a response or a rebase this refresh started, in the
// environment that its record names, which is so prepared for the project (spec §3).
type Started struct {
	Item        string `json:"item" jsonschema:"the record's id"`
	Ref         string `json:"ref,omitempty" jsonschema:"its issue or PR, owner/repo#N, <workspace>/<TEAM>-<N> or jira:<site>/<KEY>-<N>"`
	Repo        string `json:"repo" jsonschema:"the project, owner/repo"`
	Environment string `json:"environment" jsonschema:"the environment the run was claimed in, where its agent now works"`
	Machine     string `json:"machine,omitempty" jsonschema:"the machine the run was claimed on, as its record names it, unless it is on the bare host there"`
}

// Plan is the evidence gathered from one read of the records: the changes it proves, and the
// records it proves nothing about.
type Plan struct {
	moves        []move
	skipped      []Skipped
	held         []Held
	waits        []Wait
	started      []Started
	keptTabs     []KeptTab
	unanswered   []Unanswered // the machines that do not answer (rex.go)
	warnings     []string
	panes        []paneOp             // what records say of their panes (panes.go), changed after the moves
	oldPanes     []oldPaneOp          // triage agents' old panes to drop (rex.go), after the panes
	triage       []triageOp           // the triage records' changes (triage.go), made after the moves
	tickets      []ticketOp           // the Jira tickets moved (jira.go), noted on their records after the moves
	followed     []Applied            // follow-ups retried, written already (run.go), reported after the moves
	spares       []spare              // runs' spare checkouts removed (spare.go), made after the moves
	watch        watched              // what was read of GitHub, kept by KeepRead (watch.go)
	keptState    timeSnapshot         // kept-tab timestamps, saved by KeepKeptTabs (kept.go)
	blockedState timeSnapshot         // blocked-pane timestamps, saved by KeepBlockedPanes (panes.go)
	runs         []engine.FilesResult // what the runs settled while gathering wrote (run.go)
	err          error                // why gathering stopped; nil when it did not
}

// Err is why the plan could not be gathered: a run's lock was not taken, or what a run proved could
// not be written. The runs settled before it are written.
func (p Plan) Err() error { return p.err }

// Interrupted is err, which kept the plan from being applied, naming what the runs settled while it
// was gathered wrote: it is on their records, and no later refresh reports it.
func (p Plan) Interrupted(err error) error {
	var done []string
	for _, m := range p.moves {
		if m.Settled {
			done = append(done, strings.TrimSpace(m.Item+" "+m.To+" "+m.PR))
		}
	}
	for _, a := range p.followed {
		done = append(done, strings.TrimSpace(a.Item+" "+strings.Join(a.Followups, " ")))
	}
	if len(done) == 0 {
		return err
	}
	return fmt.Errorf("%w (already written: %s)", err, strings.Join(done, ", "))
}

// Held returns the sandboxed runs whose publish Gather held for the signing agent, in record-id
// order.
func (p Plan) Held() []Held {
	return slices.Clone(p.held)
}

// Waits returns the sandboxed runs whose next agent Gather could not start as its environment is not
// prepared for the project, in record-id order.
func (p Plan) Waits() []Wait {
	return slices.Clone(p.waits)
}

// Started returns the sandboxed runs whose next agent Gather started in a named environment, in
// record-id order.
func (p Plan) Started() []Started {
	return slices.Clone(p.started)
}

// KeptTabs returns the DONE or DROPPED records whose tabs Gather could not close because their
// agents are working or blocked, once that has lasted longer than the configured time, in
// record-id order.
func (p Plan) KeptTabs() []KeptTab {
	return slices.Clone(p.keptTabs)
}

// Unanswered returns the other machines whose rex server does not answer, by name, each with the records
// that were left as they are for it.
func (p Plan) Unanswered() []Unanswered {
	return slices.Clone(p.unanswered)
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
	summary   string // the record's summary when read, which an acked status builds on
	ack       string // the summary an acked status writes
	wasStatus string // the sent status when read, which Status replaces
	pane, ws  string // the marker when read
	paneOn    string // the machine of pane, as the record has it
}

// gatherer is one Gather's state: what it asked once and reuses.
type gatherer struct {
	Reconciler
	refs        map[note.Ref]evidence
	members     map[string][]*record.Record // a batch's members, by the batch's id
	records     map[string]*record.Record   // every record, by id
	servers     *machine.Servers            // each machine's rex, its agents read once
	watched     watched
	keptRunning []keptObservation
	keptUnknown map[keptKey]bool
	left        map[string]bool // the records left as they are, by id: their machine did not answer, or Skip has them left alone
}

// skips reports whether project repo is left alone.
func (r Reconciler) skips(repo string) bool { return r.Skip != nil && repo != "" && r.Skip(repo) }

// Skips reports whether rec is left alone, for its project, or its ref's when it names none. A record of
// neither is no project's.
func (r Reconciler) Skips(rec *record.Record) bool { return r.skips(cmp.Or(rec.Repo, rec.Ref.Repo)) }

// leaves reports whether rec is left as it is: it is skipped, or a machine of it does not answer.
func (g *gatherer) leaves(rec *record.Record) bool { return g.Skips(rec) || g.silent(rec) }

// gatherer is a gatherer that has asked nothing yet.
func (r Reconciler) gatherer() *gatherer {
	return &gatherer{Reconciler: r, refs: map[note.Ref]evidence{}, left: map[string]bool{}, members: map[string][]*record.Record{}, records: map[string]*record.Record{},
		servers: machine.NewServers(r.Rex, r.Machines)}
}

// Gather asks GitHub and rex about every record of recs that is not DONE or DROPPED, in the
// order given, and returns what the answers prove. recs is every record of the vault: the
// triage step looks a candidate's ref up among them. A DONE or DROPPED record's finished fresh
// dispatch has its tab closed here, then its checkout removed, and its pane and ws dropped by
// Apply; so does a record the plan moves to DONE or DROPPED.
//
// A record with a run is settled in its turn, and written then. What the order of that matters to
// is kept by it: the follow-ups owed are filed before any record is checked, so a publish lists
// them, and a batch comes after its members, whose moves it counts.
//
// Every other machine is asked first whether it answers. The records of one that does not are left as
// they are, whatever else is known of them ([Plan.Unanswered]): an agent there may well be at work. So are
// those of the projects of Skip, of which neither GitHub nor anything else is asked.
func (r Reconciler) Gather(ctx context.Context, recs []*record.Record) Plan {
	g := r.gatherer()
	members := g.members
	var p Plan
	g.servers.Ask(ctx)
	recs = g.retryFollowups(ctx, &p, recs)
	for _, rec := range recs {
		g.records[rec.ID] = rec
	}
	if p.err != nil {
		return p
	}
	if g.Watch != nil {
		var warnings []string
		g.watched, warnings = g.Watch.read(ctx, recs, g.Skips)
		p.watch, p.warnings = g.watched, append(p.warnings, warnings...)
	}
	var batches, triagePanes []*record.Record
	for _, rec := range recs {
		lines := g.deps().Unplaced(rec)
		if line := g.notConfigured(rec); line != "" && len(lines) == 0 {
			lines = []string{line}
		}
		for _, line := range lines {
			p.warnings = append(p.warnings, rec.ID+": "+line)
		}
		if rec.Batch != "" {
			members[rec.Batch] = append(members[rec.Batch], rec)
		}
		if g.leaves(rec) {
			g.left[rec.ID] = true
			g.noteKeptTab(rec, paneKey(rec), nil, true, "")
			continue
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
		g.whole(&p, rec, func() { g.item(ctx, &p, rec) })
		if p.err != nil {
			return p
		}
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
		if g.whole(&p, rec, func() { g.batch(ctx, &p, rec, members[rec.ID], states) }); p.err != nil {
			return p
		}
	}
	g.spares(ctx, recs, &p)
	g.sweep(ctx, &p)
	g.panes(ctx, recs, &p)
	removed := map[string]bool{}
	for _, m := range p.moves {
		removed[m.Workspace] = true
	}
	for _, s := range p.spares {
		removed[s.ws] = true
	}
	p.warnings = append(p.warnings, g.deps().SweepBookmarks(ctx, recs, removed)...)
	g.triage(ctx, recs, &p)
	g.triageAgents(ctx, recs, &p)
	for _, rec := range triagePanes {
		if p.closes(rec.Ref) {
			continue
		}
		if dropped, reason := g.todoPane(ctx, &p, rec); !dropped && reason != "" {
			p.skipped = append(p.skipped, Skipped{Item: rec.ID, Ref: rec.Ref.String(), Reason: reason})
		}
	}
	g.settleKeptTabs(&p)
	p.unanswered = g.unanswered(recs)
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
	m := move{Applied: Applied{Applied: run.Applied{Item: rec.ID, From: from.String()}}, from: from, kind: rec.Kind,
		summary: rec.Summary, pane: rec.Pane, paneOn: rec.PaneMachine, ws: rec.WS}.transition(to, summary)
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
// pane, then sent, then acked once refresh has read a reply (`acked: true`); "" for any other
// kind.
func sentStatus(r *record.Record) string {
	switch {
	case r.Kind != record.KindSend:
		return ""
	case r.Acked:
		return statusAcked
	case r.Pane == "":
		return statusToSend
	}
	return statusSent
}

// item checks one record: GitHub first, as the strongest evidence, then its run, then a
// reply. The first that proves a change wins.
func (g *gatherer) item(ctx context.Context, p *Plan, rec *record.Record, extraReasons ...string) {
	from := rec.State
	if from == note.Done || from == note.Dropped {
		if from == note.Done {
			g.closeTask(ctx, p, rec)
			g.lateTicket(ctx, p, rec)
		}
		g.finished(ctx, p, rec)
		return
	}
	status := sentStatus(rec)
	m := itemMove(rec)
	reasons := append([]string(nil), extraReasons...)
	checked := len(extraReasons) > 0
	if rec.Ref != (note.Ref{}) {
		checked = true
		e := g.ticket(ctx, p, rec, g.github(ctx, rec.Ref))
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
	// A fresh dispatch's record has a run: what the worker reported, or that it stopped. A
	// session's pane, recorded by a send (no ws), is the user's agent, and its leaving says
	// nothing of the record.
	if rec.WS != "" {
		now, why, settled := g.settle(ctx, p, rec)
		if settled {
			return
		}
		rec = now // what is checked from here on
		from, status, m = rec.State, sentStatus(rec), itemMove(rec)
		if why != "" {
			checked = true
			reasons = append(reasons, why)
		}
	}
	// An IN_REVIEW record's worker has nothing left to do once its PR is up: its tab closes, and
	// its checkout stays for unblock to reuse.
	if rec.Pane != "" && rec.WS != "" && from == note.InReview {
		checked = true
		c := m
		c.To, c.state, c.Pane = from.String(), from, rec.Pane
		var reason string
		if c.Tab, _, reason = g.closeTab(ctx, rec); reason == "" {
			g.rest(ctx, p, rec, environment.Unread)
			p.moves = append(p.moves, c)
			return
		}
		reasons = append(reasons, reason)
	} else if rec.WS != "" && from == note.InReview {
		g.rest(ctx, p, rec, environment.Unread)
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
			links, reason := g.reply(ctx, rec, had)
			if len(links) > 0 {
				m = m.transition(from, "")
				m.wasStatus, m.Status, m.Links = status, statusAcked, links
				m.ack = record.AckedPrefix + strings.Join(links, ", ")
				if status == statusAcked && rec.Summary != "" {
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

// rest has the environment of rec's run, in review or WAITING with no agent, hold nothing of the host for it.
// read is as run.Deps.Rest has it.
func (g *gatherer) rest(ctx context.Context, p *Plan, rec *record.Record, read environment.Reading) {
	if why := g.deps().Rest(ctx, rec, read); why != "" {
		p.warnings = append(p.warnings, why)
	}
}

// itemMove is recordMove for a record that is still open.
func itemMove(rec *record.Record) move {
	m := recordMove(rec)
	if rec.State == note.InReview && rec.PR == "" {
		// The worker linked its PR in the summary only: any change refresh makes sets it as the
		// record's pr, and a record it leaves gets a change of its own.
		m.PR = rec.SummaryPR()
	}
	return m
}

// todoPane checks a TODO record with a send's pane and no ws (spec §9.1): once rex no longer
// lists the pane, it plans dropping it while keeping the record TODO and returns true; otherwise
// it returns why the pane stayed ("" when the record has no such pane).
func (g *gatherer) todoPane(ctx context.Context, p *Plan, rec *record.Record) (dropped bool, reason string) {
	if rec.Pane == "" || rec.WS != "" || rec.State != note.Todo {
		return false, ""
	}
	gone, reason := g.paneGone(ctx, rec)
	if gone {
		m := move{Applied: Applied{Applied: run.Applied{Item: rec.ID, From: rec.State.String(), To: rec.State.String()}, Pane: rec.Pane},
			from: rec.State, state: rec.State, kind: rec.Kind, summary: rec.Summary, pane: rec.Pane, paneOn: rec.PaneMachine, ws: rec.WS}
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
	m := move{Applied: Applied{Applied: run.Applied{Item: rec.ID, From: from.String(), To: from.String()}}, from: from, state: from,
		kind: rec.Kind, pane: rec.Pane, paneOn: rec.PaneMachine, ws: rec.WS}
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
		tab, kept, reason := g.closeTab(ctx, rec)
		if reason != "" {
			g.noteKeptTab(rec, paneKey(rec), kept, kept == nil, reason)
			return m, reason
		}
		m.Pane, m.Tab = rec.Pane, tab
	}
	if g.deps().Misplaced(rec, rec.WS) {
		return m, "" // it stays, as Gather warned
	}
	if reason := g.deps().RemoveCheckout(ctx, rec, rec.WS); reason != "" {
		return m, reason
	}
	m.Workspace = rec.WS
	g.forget(p, rec, rec.WS)
	return m, ""
}

// forget drops what is kept of ws, a removed checkout of rec: what its environment
// keeps of its run and its place in the trust files.
func (g *gatherer) forget(p *Plan, rec *record.Record, ws string) {
	id := rec.ID
	if g.Run.Away != nil && g.Run.Away(rec, ws) {
		return // RemoveCheckout had its environment remove it all, and nothing here trusts a path there
	}
	for _, left := range g.Environment.Remove(dispatch.PlacedOf(rec, ws)) {
		p.warnings = append(p.warnings, fmt.Sprintf("%s: its checkout %s is removed but %s", id, ws, left))
	}
	for _, f := range g.TrustFiles {
		if err := trust.Remove(f, ws); err != nil {
			p.warnings = append(p.warnings, fmt.Sprintf("%s: its checkout %s is removed but still trusted: %v; remove it there by hand", id, ws, err))
		}
	}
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
	p.moves = append(p.moves, move{Applied: Applied{Applied: run.Applied{Item: rec.ID, Ref: ref.String(), From: done.String(), To: done.String()}, Task: ref.String()},
		from: done, state: done, kind: rec.Kind})
}

// transition is m as a transition to state s with summary.
func (m move) transition(s note.State, summary string) move {
	m.To, m.state, m.Summary = s.String(), s, summary
	return m
}

// Apply applies the plan in tx, the records as they are now, one change at a time and in the
// order of the plan. What a run wrote already is only reported. A change to a record that is gone,
// or whose state, ref, marker or sent status changed since the plan's read, is skipped. date,
// YYYY-MM-DD, is the close date a move to DONE or DROPPED writes and the creation date of a new
// triage record. It returns what it applied, and every record it skipped, the plan's included.
func (p Plan) Apply(tx *record.Tx, date string) (applied []Applied, skipped []Skipped, err error) {
	skipped = append(skipped, p.skipped...)
	for _, m := range p.moves {
		if !m.Settled {
			if err := m.apply(tx, date); err != nil {
				skipped = append(skipped, Skipped{Item: m.Item, Ref: m.Ref, Reason: err.Error()})
				continue
			}
		}
		applied = append(applied, m.Applied)
	}
	a, s, err := p.applyPanes(tx)
	applied, skipped = append(applied, a...), append(skipped, s...)
	if err != nil {
		return applied, skipped, err
	}
	a, s, err = p.applyOldPanes(tx)
	applied, skipped = append(applied, a...), append(skipped, s...)
	if err != nil {
		return applied, skipped, err
	}
	a, s, err = p.applySpares(tx)
	applied, skipped = append(applied, a...), append(skipped, s...)
	if err != nil {
		return applied, skipped, err
	}
	if a, err = p.applyTickets(tx); err != nil {
		return applied, skipped, err
	}
	applied = append(append(applied, a...), p.followed...)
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
	if r.State != m.from {
		return fmt.Errorf("it moved from %s to %s since refresh read it", m.from, r.State)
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
	if m.Pane != "" && (r.Pane != m.Pane || r.PaneMachine != m.paneOn) {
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
	if m.state != m.from {
		if err := r.Move(m.state, m.Summary, date); err != nil {
			return err
		}
	}
	if m.ack != "" {
		// A reply marks the record acked and adds to what it linked already.
		r.Acked = true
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
	return tx.Update(r)
}
