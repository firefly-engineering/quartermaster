package vocab

import "slices"

// Record is a record as the worklog's verbs print it and bosun reads it: the one shape both
// encode and decode (spec §4.5). The JSON schemas of the worklog's tools come from it, so its
// tags, and the order of its fields, are what their other consumers read too.
type Record struct {
	ID          string       `json:"id" jsonschema:"the record's id, its file name without .md"`
	Path        string       `json:"path" jsonschema:"its file in the vault, items/<id>.md; link it as [[items/<id>|label]]"`
	Link        string       `json:"link" jsonschema:"its wikilink for a journal Part, [[items/<id>|<title or id>]]"`
	State       string       `json:"state" jsonschema:"TODO, IN_PROGRESS, IN_REVIEW, WAITING, DONE or DROPPED; any state but TODO claims its issue"`
	Title       string       `json:"title,omitempty"`
	Repo        string       `json:"repo,omitempty" jsonschema:"its project, owner/repo"`
	Ref         string       `json:"ref,omitempty" jsonschema:"the issue it is about, owner/repo#N, <workspace>/<TEAM>-<N> or beadwork:owner/repo/<task>"`
	Batch       string       `json:"batch,omitempty" jsonschema:"the id of the batch it is a member of, whose agent works it"`
	Tier        string       `json:"tier,omitempty"`
	Route       string       `json:"route,omitempty"`
	Labels      []string     `json:"labels,omitempty"`
	Summary     string       `json:"summary,omitempty" jsonschema:"the PR, commit, evidence or reason of its last transition, plain prose: its URLs are pr and links"`
	PR          string       `json:"pr,omitempty"`
	Links       []string     `json:"links,omitempty" jsonschema:"the other URLs its summary linked, in order"`
	Next        int          `json:"next,omitempty" jsonschema:"its rank in Next, 1 first; absent when it is not in Next"`
	Run         string       `json:"run,omitempty" jsonschema:"its ▶ URL; absent without a prompt, or on a vault with no Shell commands id"`
	Kind        Kind         `json:"kind,omitempty" jsonschema:"what the record is: issue, batch, decision, triage, action, ritual, event or send"`
	Action      bool         `json:"action,omitempty" jsonschema:"a manual action: it has a done checkbox, and only the user ticks it"`
	Done        bool         `json:"done,omitempty" jsonschema:"a manual action's checkbox is ticked"`
	Created     string       `json:"created,omitempty"`
	Closed      string       `json:"closed,omitempty"`
	Reopened    string       `json:"reopened,omitempty" jsonschema:"when its issue was reopened on the tracker, as bosun last answered by reopening it"`
	Prompt      *PromptBlock `json:"prompt,omitempty" jsonschema:"its qm-prompt block"`
	Dispatch    *Marker      `json:"dispatch,omitempty" jsonschema:"its dispatch marker, absent when it has none"`
	Phase       Phase        `json:"phase,omitempty" jsonschema:"how far its worker's run has got: working, question, stuck, stalled, exited, refused-report, awaiting, review, refused or published; absent with no run"`
	Stage       Stage        `json:"stage,omitempty" jsonschema:"which agent's turn the run is at: implement, rework, review, respond or publish; absent with no run"`
	Rework      string       `json:"rework,omitempty" jsonschema:"what became of the run's rework: reworked, kept-first or refused, with why; absent with none or while it works"`
	ReviewRound int          `json:"review_round,omitempty" jsonschema:"how many reviewers the run has been given"`
	HoldOverdue bool         `json:"hold_overdue,omitempty" jsonschema:"the publish of its run has been held for the signing agent for longer than [refresh] held_after, so it waits on the developer"`
	Branches    []string     `json:"branches,omitempty" jsonschema:"a sandboxed run's branches the publisher pushed, bottom of the stack first"`
}

// Marker is an item's dispatch marker (spec §4.1).
type Marker struct {
	Pane string `json:"pane,omitempty" jsonschema:"the pane its prompt was last sent to"`
	// PaneMachine is where Pane is (ADR 0033): its id says nothing on another machine's rex.
	PaneMachine string `json:"pane_machine,omitempty" jsonschema:"the configured machine whose rex has the pane; absent for this one"`
	Ws          string `json:"ws,omitempty" jsonschema:"a fresh dispatch's checkout path"`
	// Machine is where Ws is (ADR 0033): work that goes on goes back there.
	Machine string `json:"machine,omitempty" jsonschema:"the configured machine the checkout is on; absent when this machine has no name in the config"`
	// Model and Harness are the channel its worker last ran on (ADR 0024), by config name, which a
	// dispatch again reuses while it can.
	Model          string `json:"model,omitempty" jsonschema:"the model its worker runs, by its name in config"`
	Harness        string `json:"harness,omitempty" jsonschema:"the harness its worker runs through, by its name in config"`
	HarnessVersion string `json:"harness_version,omitempty" jsonschema:"the version of the harness the worker started on; absent when unknown"`
}

// PromptBlock is a work item's prompt block.
type PromptBlock struct {
	To   string `json:"to" jsonschema:"the workspace label"`
	Body string `json:"body"`
}

// Marker is the record's dispatch marker, the zero one when it has none.
func (r Record) Marker() Marker {
	if r.Dispatch == nil {
		return Marker{}
	}
	return *r.Dispatch
}

// Marked reports whether the record was sent somewhere, by a session or a fresh dispatch.
func (r Record) Marked() bool { m := r.Marker(); return m.Pane != "" || m.Ws != "" }

// Claimed reports whether the record claims its issue: in any state but TODO, which is the
// backlog (ADR 0021). A finished record claims it still; Terminal tells one from a record that
// someone works.
func (r Record) Claimed() bool { return r.State != Todo }

// Requester is who asks to reopen a finished record (spec §4.3).
type Requester string

// The requesters of a reopen.
const (
	ByDeveloper Requester = "the developer" // item_upsert's reopen
	ByBosun     Requester = "bosun"         // item_upsert's reopen with unattended
	ByClaim     Requester = "claim"
	ByRefresh   Requester = "refresh"
	ByRituals   Requester = "rituals"
)

// reopens is the table of the moves out of `DONE` and `DROPPED`, back to `TODO` (spec §4.3): for
// each requester, the states and the kinds it may reopen. A manual action is in no row: nothing
// unticks one.
var reopens = map[Requester]struct {
	from  []string
	kinds []Kind
}{
	ByDeveloper: {[]string{Done, Dropped}, []Kind{KindIssue, KindBatch, KindDecision, KindTriage, KindRitual, KindEvent, KindSend}},
	ByBosun:     {[]string{Done}, []Kind{KindIssue, KindTriage}},
	ByClaim:     {[]string{Done}, []Kind{KindTriage}},
	ByRefresh:   {[]string{Done}, []Kind{KindTriage}},
	ByRituals:   {[]string{Done}, []Kind{KindRitual}},
}

// stopped are the phases of a WAITING triage record whose agent is gone, which the developer may
// reopen too.
var stopped = []Phase{PhaseStalled, PhaseExited, PhaseRefusedReport}

// Reopenable reports whether by may reopen the record. Beside the table, the developer may also
// reopen a triage record that is `WAITING` because its agent stalled or exited, to have its issue
// triaged again. A record that says no kind is an issue's.
func (r Record) Reopenable(by Requester) bool {
	kind := r.Kind
	if kind == "" {
		kind = KindIssue
	}
	rule := reopens[by]
	if slices.Contains(rule.from, r.State) && slices.Contains(rule.kinds, kind) && !r.Done {
		return true
	}
	return by == ByDeveloper && kind == KindTriage && r.State == Waiting && slices.Contains(stopped, r.Phase)
}
