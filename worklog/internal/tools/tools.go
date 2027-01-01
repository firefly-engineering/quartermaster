// Package tools holds the note's operations (docs/spec.md §6), each defined once and served
// two ways: as an MCP tool by `worklog serve`, and as a verb of `worklog note`.
//
// The pattern: a tool is one function from a typed input to a typed output, wrapped in a
// [Def] that names it as a tool and as a verb. The MCP server derives the JSON schemas of the
// input and output from those types, so their fields carry `json` and `jsonschema` tags; the
// CLI decodes the same input from one JSON argument and prints the same output as JSON. To add
// a tool, write its input and output types and its function next to the ones in day.go, and
// list its Def in [AllFrom]. A mutating tool does its edit inside [engine.Engine.Mutate], from
// Deps.engine; nothing else writes a note.
//
// claim.go takes a record's lock for work started by hand (spec §9.3). click.go handles what
// `worklog send` does with a ▶ or a choice ([Deps.Click], spec §9.1), which a test checks against what
// the view model's rows offer.
//
// reports.go and renew.go are operations of a CLI verb of their own, for bosun, and no tool: [Deps.Reports],
// and [Deps.Renew], which renews the tokens of the runs on other machines (ADR 0033).
//
// Like every package but main, this one reads neither the environment nor the cwd: [Deps]
// carries the configuration, the clock, and the paths of jj, git, gh and rex.
package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/firefly-engineering/quartermaster/internal/decision"
	"github.com/firefly-engineering/quartermaster/internal/ghcache"
	"github.com/firefly-engineering/quartermaster/internal/quota"
	"github.com/firefly-engineering/quartermaster/internal/tracker"
	"github.com/firefly-engineering/quartermaster/internal/vocab"
	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/dispatch"
	"github.com/firefly-engineering/quartermaster/worklog/internal/engine"
	"github.com/firefly-engineering/quartermaster/worklog/internal/environment"
	"github.com/firefly-engineering/quartermaster/worklog/internal/hosttools"
	"github.com/firefly-engineering/quartermaster/worklog/internal/machine"
	"github.com/firefly-engineering/quartermaster/worklog/internal/ritual"
	"github.com/firefly-engineering/quartermaster/worklog/internal/send"
)

// Deps are what the tools need from outside, all resolved by main.
type Deps struct {
	// Wrote is told of each vault file a tool changes (engine.Engine.Wrote), but by view, which is
	// nothing to bosun; nil for none.
	Wrote  func(rel string)
	Config config.Config
	// Meter reads the quotas a send resolves a tier's channel by (ADR 0024); the zero Meter reads
	// none, so every quota is unknown and the first channel of the tier's minimum model wins.
	Meter quota.Meter
	Now   func() time.Time // the clock; tools read it in UTC
	// Host is the programs main found: rex, jj, git and gh (package hosttools).
	Host hosttools.Tools
	// GHCache is the ETag cache of gh's REST reads, in the worklog's cache directory; nil
	// caches nothing.
	GHCache *ghcache.Cache
	// CacheDir is where refresh keeps what it read of GitHub, beside the ETag cache; "" keeps
	// nothing, so every refresh reads every open record.
	CacheDir string
	// StateDir is the worklog's state directory, where refresh keeps kept-tab timestamps
	// (kept-tabs.json) and since when each sandboxed, unattended pane is blocked
	// (blocked-panes.json), which attention reads too; "" keeps nothing across refreshes, so
	// refresh and attention count such a pane as waiting on the developer at once.
	StateDir string
	Ritual   ritual.Runner // runs a ritual's check, stdout discarded; nil fails every check to start
	// Act runs a ritual's action, or a review's tuicr, in the terminal it is called from, with
	// the standard streams of that process, so the developer can answer it, in dir, or where that
	// process is when ""; nil runs none
	// (RitualExec, Review).
	Act func(ctx context.Context, dir string, argv []string) error
	// Capture runs argv, looked up on PATH, and returns its standard output: what a review reads
	// of tuicr; nil runs none (Review).
	Capture func(ctx context.Context, argv []string) ([]byte, error)
	Exe     string // the path of this worklog executable, which a ritual's, review's or publish's tab and a closing line's note command run; "" when unknown
	// ClosingFlags is the --config and --vault flags a prompted unsandboxed agent is told to pass
	// to `worklog note` instead of the MCP tools (spec §9.1); zero when the configured vault
	// matches the default config's.
	ClosingFlags config.Flags
	Home         string          // the directory a ritual's tab starts in; "" for rex's default
	Linear       *tracker.Linear // every configured Linear workspace's tracker; nil when not built
	Jira         *tracker.Jira   // every configured Jira site's tracker (ADR 0034); nil when not built
	// Beadwork is the private trackers of the projects that have one (ADR 0017), each synced
	// around its reads and writes; nil when no project has one.
	Beadwork *tracker.SyncedBeadwork
	// Machines are the configured machines that are not this one, by name (ADR 0033).
	Machines map[string]machine.Machine
	// Environment is where a sandboxed run's agent works (ADR 0032); required.
	Environment environment.Environments
	// Format runs a project's formatter, argv looked up on PATH, in dir, for the publisher (spec
	// §9.2); nil runs none.
	Format func(ctx context.Context, dir string, argv []string) error
	// PublisherDir holds the publisher's own repositories (spec §9.2, run.Settings.PublisherDir),
	// under the worklog's state directory; "" has none.
	PublisherDir string
	// TempDir is where a throwaway repository is made, resolved once by main
	// (dispatch.Dispatcher.TempDir).
	TempDir string
	// Decisions is the model a run's decisions are put to (spec §9.4), at the config's thresholds;
	// the zero Module is off.
	Decisions decision.Module
}

// Tool is one operation, servable over MCP and runnable from the CLI.
type Tool interface {
	// Names are the MCP tool name, as `day_open`, and the `worklog note` verb, as `open`.
	Names() (tool, verb string)
	// AddTo registers the tool on an MCP server.
	AddTo(s *mcp.Server)
	// Call runs the tool on a JSON object input, as the CLI does, and returns its output as
	// indented JSON. An empty input is `{}`.
	Call(ctx context.Context, input []byte) ([]byte, error)
	// Help is what `worklog note <verb> --help` prints: the description and each input field.
	Help() (string, error)
	description() string
}

// Def defines a tool from its function. In and Out are structs: their JSON schemas are the
// tool's input and output schemas.
type Def[In, Out any] struct {
	Name, Verb, Description string
	ReadOnly                bool // the tool never writes
	Run                     func(ctx context.Context, in In) (Out, error)
}

// Names implements Tool.
func (d Def[In, Out]) Names() (tool, verb string) { return d.Name, d.Verb }

func (d Def[In, Out]) description() string { return d.Description }

// AddTo implements Tool.
func (d Def[In, Out]) AddTo(s *mcp.Server) {
	t := &mcp.Tool{Name: d.Name, Description: d.Description}
	if d.ReadOnly {
		t.Annotations = &mcp.ToolAnnotations{ReadOnlyHint: true}
	}
	mcp.AddTool(s, t, func(ctx context.Context, _ *mcp.CallToolRequest, in In) (*mcp.CallToolResult, Out, error) {
		out, err := d.Run(ctx, in)
		return nil, out, err
	})
}

// Call implements Tool. Unknown input fields are refused, as the MCP schema refuses them.
func (d Def[In, Out]) Call(ctx context.Context, input []byte) ([]byte, error) {
	var in In
	if len(bytes.TrimSpace(input)) == 0 {
		input = []byte("{}")
	}
	dec := json.NewDecoder(bytes.NewReader(input))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&in); err != nil {
		// encoding/json has no type for this error, only its text.
		if strings.HasPrefix(err.Error(), "json: unknown field ") {
			return nil, fmt.Errorf("%s: input: %w%w", d.Name, err, unknownField{})
		}
		return nil, fmt.Errorf("%s: input: %w", d.Name, err)
	}
	if dec.More() {
		return nil, fmt.Errorf("%s: input: one JSON object, not more", d.Name)
	}
	out, err := d.Run(ctx, in)
	if err != nil {
		return nil, err
	}
	b, err := json.MarshalIndent(out, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(b, '\n'), nil
}

func bind[In, Out any](get func() Deps, fn func(Deps, context.Context, In) (Out, error)) func(context.Context, In) (Out, error) {
	return func(ctx context.Context, in In) (Out, error) { return fn(get(), ctx, in) }
}

// All returns every tool using fixed dependencies d, in spec §6's order.
func All(d Deps) []Tool { return AllFrom(func() Deps { return d }) }

// AllFrom returns every tool in spec §6's order, calling get for each invocation so a long-lived
// server can reload its configuration without re-registering tools.
func AllFrom(get func() Deps) []Tool {
	return []Tool{
		Def[DayOpenInput, DayOpenOutput]{
			Name: "day_open", Verb: "open",
			Description: "Create today's journal (ADR 0021): the status line and the previous note's unmet objectives, as " +
				"written. No Next, no buckets, no carry-over: the open work items are records, on the dashboard. A note " +
				"prepared ahead is kept: it gains only the unmet objectives and, with the obsidian surface on, the sections (Landed, Opened, Still moving: " +
				"Obsidian views of the day's records) it lacks, and its status line reads open. " +
				"One that does not parse is refused.",
			Run: bind(get, Deps.dayOpen),
		},
		Def[DaySectionsInput, DaySectionsOutput]{
			Name: "day_sections", Verb: "sections",
			Description: "Add to the note of a date the sections Landed, Opened and Still moving it lacks, under its " +
				"objectives: each embeds a view of that day's records. day_open does it for today's note; this is for a " +
				"note of an earlier day, which gains them only when the developer asks. A note that has them is left alone. The views are Obsidian's: refused " +
				"when [dashboard] surfaces in the config leaves obsidian out.",
			Run: bind(get, Deps.daySectionsAdd),
		},
		Def[DayReadInput, DayReadOutput]{
			Name: "day_read", Verb: "read", ReadOnly: true,
			Description: "Return the day's journal as structured data (status, objectives, Parts, parse errors; not the Landed, Opened and Still moving sections, which only embed views) and the open " +
				"records: those in Next first, by rank, then by project and id, each with its state, ref, tier, route, " +
				"summary, rank, ▶ link (Obsidian's, if it has one), prompt and dispatch marker. Optional repo (owner/repo) filters records to that " +
				"project and the journal to status, objectives and that project's section, dropping bosun, carry_over and " +
				"process. A date reads an older note, of the old layout " +
				"too, for history; the records are always the open ones now. Today's journal need not exist: with none, \"note\" is " +
				"null and the records are still listed (a date asked for by name with no note is an error).",
			Run: bind(get, Deps.dayRead),
		},
		Def[AttentionInput, AttentionOutput]{
			Name: "attention", Verb: "attention", ReadOnly: true,
			Description: "List what waits on the user, read-only (ADR 0014, ADR 0018). in_session: every agent pane whose " +
				"program reports blocked, with the record whose dispatch marker records the pane, if any — except that a " +
				"sandboxed, unattended record's pane appears only once it has been blocked longer than [refresh] blocked_after " +
				"(default 2m), so self-expiring prompts read as working. async: every " +
				"open record that is WAITING on a question, a stuck (with its tier) or a stalled worker, whose run is to be reviewed before it is published, or whose publish was refused, every run whose publish the signing agent has held for longer than [refresh] held_after (default 30m), and " +
				"every open record of kind decision, triage, ritual or event. Each has its project, record id and pane " +
				"where known; `worklog jump` takes a pane or a record id. Needs rex for in_session only: without it, a " +
				"warning says so",
			Run: bind(get, Deps.attention),
		},
		Def[ObjectiveSetInput, ObjectiveSetOutput]{
			Name: "objective_set", Verb: "objective",
			Description: "Add an objective (no row), or change one by its 1-based row: refine its objective or " +
				"done-condition (stamped `(refined HH:MM UTC: <reason>)`, reason required), set its progress, or " +
				"settle it as DONE or DROPPED (progress says why). Opens today's journal lazily if it does not exist yet.",
			Run: bind(get, Deps.objectiveSet),
		},
		Def[ItemUpsertInput, ItemUpsertOutput]{
			Name: "item_upsert", Verb: "item",
			Description: "Create a work item, a record items/<id>.md, or update one: title (a leading link to the record's " +
				"own ref and its : or — separator are dropped; a title left empty is refused), repo, ref (owner/repo#N, " +
				"<workspace>/<TEAM>-<N> for Linear, jira:<site>/<KEY>-<N> for Jira, or beadwork:owner/repo/<task>; it names the record), tier, route, " +
				"labels, free notes, and the prompt that starting it sends. The id is derived from the ref; a record with no ref " +
				"names its own. There is no bucket. An update changes only the fields given and keeps the state, summary " +
				"and rank. It warns, and writes all the same, when the record is TODO with a /… route and no prompt, " +
				"so starting it cannot send that command",
			Run: bind(get, Deps.itemUpsert),
		},
		Def[BatchUpsertInput, BatchUpsertOutput]{
			Name: "batch_upsert", Verb: "batch",
			Description: "Create or rewrite a batch (ADR 0023), a record of kind batch with no ref: several issues of one project " +
				"run by one agent. It writes the batch's title, repo, tier and prompt, and batch: <id> on each member, in one " +
				"commit. Members are issue records that exist; one that is claimed, or in another open batch, refuses the " +
				"whole write. A batch that is IN_PROGRESS, DONE or DROPPED is refused. It moves no state: task_dispatch " +
				"with the batch's id claims it and its members",
			Run: bind(get, Deps.batchUpsert),
		},
		Def[ItemTransitionInput, ItemTransitionOutput]{
			Name: "item_transition", Verb: "transition",
			Description: "Move a record through the state model (spec §4.3) with a summary: the PR, commit, evidence or " +
				"reason. Refuses an illegal move. Any state but TODO claims the record's issue. DONE or DROPPED sets its " +
				"closed date and takes it out of Next. A manual action can only be ticked, to DONE. With part N, the " +
				"journal's Part N of the record's project gains a line linking the record, in the same commit",
			Run: bind(get, Deps.itemTransition),
		},
		Def[PartWriteInput, PartWriteOutput]{
			Name: "part_write", Verb: "part",
			Description: "Create or rewrite one Part of a project whole: its number, kind (Human session, Agent " +
				"batch or Land), title, icon (🔄 running, 🔍 in review, ✅ done; written, never derived) and body. " +
				"The body is markdown: lines, a table, anchors (a paragraph ending ^<id>); no heading or work item. " +
				"Opens today's journal lazily if it does not exist yet.",
			Run: bind(get, Deps.partWrite),
		},
		Def[ActionUpsertInput, ActionUpsertOutput]{
			Name: "action_upsert", Verb: "action",
			Description: "Create, reword or move a manual action: a record with a done checkbox, that only the user can do. " +
				"It keeps the box as it is: item_transition ticks it, and nothing unticks it",
			Run: bind(get, Deps.actionUpsert),
		},
		Def[ProcessSetInput, ProcessSetOutput]{
			Name: "process_set", Verb: "process",
			Description: "Legacy: add a Process entry to a note of the old layout, or reword or settle one by its 1-based place. " +
				"Nothing carries Process over: a process change to keep is a decision record (item_upsert). " +
				"Opens today's journal lazily if it does not exist yet.",
			Run: bind(get, Deps.processSet),
		},
		Def[NextSetInput, NextSetOutput]{
			Name: "next_set", Verb: "next",
			Description: "Write the ranks of Next: the named records, in order, get 1..n (at most five) and every other " +
				"record loses its rank, in one commit. A finished record cannot be ranked. It warns, and writes all " +
				"the same, for a TODO record with a /… route and no prompt",
			Run: bind(get, Deps.nextSet),
		},
		Def[StatusSetInput, StatusSetOutput]{
			Name: "status_set", Verb: "status",
			Description: "Rewrite the status line: `**HH:MM UTC, <label>:** <text>`, at the clock's time or at. " +
				"Opens today's journal lazily if it does not exist yet.",
			Run: bind(get, Deps.statusSet),
		},
		Def[CarryOverVerdictInput, CarryOverVerdictOutput]{
			Name: "carryover_verdict", Verb: "verdict",
			Description: "Removed (ADR 0021): the journal has no carry-over. Always an error naming the ADR. A work item is " +
				"a record that stays open until item_transition closes it.",
			Run: bind(get, Deps.carryOverVerdict),
		},
		Def[MigrateInput, MigrateOutput]{
			Name: "migrate", Verb: "migrate",
			Description: "One-off (ADR 0021): turn the open work items of the latest note of the old layout, and its carry-over " +
				"rows not closed, into records, one commit. Idempotent: a record that exists is left alone and reported. The old " +
				"note is not rewritten. Returns the records created, the existing ones and a map from each old item id to " +
				"its record's id.",
			Run: bind(get, Deps.migrate),
		},
		Def[DashboardInput, DashboardOutput]{
			Name: "dashboard", Verb: "dashboard",
			Description: "Write the dashboard's files for Obsidian; refused when [dashboard] surfaces in the config leaves obsidian out (the developer then has " +
				"`worklog dash`, if terminal is on). They are Work items.base (the Bases views over the records: Waiting on you, Next, Quick feedback, Design session, " +
				"In progress, In review, Agent queue, Backlog; and Landed, Opened, Still moving, which a day's note embeds) and Dashboard.md (which embeds the others) at the vault's root, " +
				"beside the dated notes, Projects.md (one checkbox property per project, which switches it on or off), and the CSS " +
				"snippet .obsidian/snippets/quartermaster-dashboard.css, which the developer enables once in Obsidian. A view, " +
				"formula or file the developer edited is kept unless force, and named in warnings; the others are brought up to what this " +
				"worklog generates, as every refresh does too. Projects.md is only completed: " +
				"a project it lacks is added ticked and a value is never flipped, force or not.",
			Run: bind(get, Deps.dashboard),
		},
		Def[PulseInput, PulseOutput]{
			Name: "pulse", Verb: "pulse",
			Description: "Bring the pulse up to date on the surfaces that are on. For obsidian, rewrite the pulse block at the top of Dashboard.md (ADR 0022), between its markers and nothing else on the page: " +
				"the pipeline (agents running against the cap, the agent queue's depth, records in review) and what is on the developer " +
				"(quick and deep counts) from the records, the cap and each account's budget from the input, and a verdict (AFK ok, " +
				"quick unblock, design session) as a callout of its own type. A block that differs only in its updated time is not " +
				"rewritten, and nothing is committed. A page with no markers is the developer's and is kept. For terminal, keep " +
				"the cap and the budgets, with the time, in pulse.json in the worklog's state directory, outside the vault, for " +
				"worklog dash; budgets_not_kept says why when it could not, which fails nothing. A surface that is off is no failure: result is then off for obsidian. bosun calls it at the end of each tick.",
			Run: bind(get, Deps.pulse),
		},
		Def[RefreshInput, RefreshOutput]{
			Name: "refresh", Verb: "refresh",
			Description: "Reconcile the records with GitHub, Linear, Jira and rex, applying only what the evidence proves " +
				"(spec §11): a merged PR or an issue closed as completed moves its item to DONE with the PR or " +
				"commit; an issue closed as not planned or a duplicate, to DROPPED; a dispatched IN_PROGRESS " +
				"item whose pane is gone or whose agent exited, to WAITING (\"worker exited\"), never DONE; a " +
				"reply with links to an item sent to another repo marks it acked. On a DONE or DROPPED item's fresh " +
				"dispatch, it closes the finished worker's tab, then, on a later refresh, removes its checkout, never " +
				"forced. Keeps each project's triage candidates as records of kind triage, and moves one to DONE " +
				"once its issue leaves triage. Moves a Jira ticket to the status its project names once its work starts, is in review or has merged. Returns what it changed and every record it checked and left, with why. " +
				"The records of the projects of a GitHub identity in skip_identities are left as they are, and not listed.",
			Run: bind(get, Deps.refresh),
		},
		Def[RitualsInput, RitualsOutput]{
			Name: "rituals", Verb: "rituals",
			Description: "Run every configured ritual's check (ADR 0019) and keep its records to match: " +
				"a due ritual (check exits non-zero, times out or does not start) gets a ritual-<name> record of kind ritual, with its scope " +
				"and action, and a ritual whose check passes moves its open record to DONE. A check's stdout is discarded " +
				"and never written; the item's summary holds one short line of its stderr. Returns each ritual's name, " +
				"scope, due and why. With no ritual configured it writes nothing.",
			Run: bind(get, Deps.rituals),
		},
		Def[PreflightInput, PreflightOutput]{
			Name: "preflight", Verb: "preflight", ReadOnly: true,
			Description: "Check, on this process's PATH, that each sandboxed harness can be launched: its program " +
				"nix, playpen.command and its account's minters. For a vm environment, that tart and its base are there, and for a container environment that Docker answers and is not rootless; for either, that a reviewer can start in the default playpen. " +
				"For a GitHub identity with a github_minter of its own, that it resolves. " +
				"It makes nothing, but keeps what nix says a program in its store needs. Returns every " +
				"harness with one line per thing missing, and a warning when its program is a script or what it needs of the nix store is not known. bosun runs it at the start of every tick.",
			Run: bind(get, Deps.preflight),
		},
		Def[RecordReadInput, RecordReadOutput]{
			Name: "record_read", Verb: "record", ReadOnly: true,
			Description: "Read one record by id or by ref, in whatever state: DONE and DROPPED included, which day_read " +
				"does not list. The record is null when none exists. It needs no journal. bosun takes a closed " +
				"record's state from here: its claim check and its events' ids.",
			Run: bind(get, Deps.recordRead),
		},
		Def[ProjectsReadInput, ProjectsReadOutput]{
			Name: "projects_read", Verb: "projects", ReadOnly: true,
			Description: "List the projects and `<owner>/*` tables the config declares, sorted, each with its Linear or Jira " +
				"mapping and effective accounts perimeter, plus default_accounts and default_environment, those of a project not listed, read-only. " +
				"bosun takes each project's Linear team, Jira project and perimeter from here.",
			Run: bind(get, Deps.projectsRead),
		},
		Def[ProjectsActiveInput, ProjectsActiveOutput]{
			Name: "projects_active", Verb: "active",
			Description: "Read which projects Projects.md switches off (a property of the project's owner/repo ticked off) " +
				"and add the projects it lacks, ticked: the config's, the `known` ones the caller names and every repo " +
				"a record names. It never flips an existing value, and writes nothing when none is missing. bosun " +
				"skips an inactive project and takes the list from here.",
			Run: bind(get, Deps.projectsActive),
		},
		Def[ProfileInput, ProfileOutput]{
			Name: "profile", Verb: "profile",
			Description: "Read what the developer chose that bosun works on, the profile property of Projects.md: a profile of the config " +
				"([profile.<name>] projects), whose projects then go first, none (every project alike) or off (bosun starts nothing " +
				"new; what runs goes on). A profile the config lacks is read as none and returned in unknown. With set it makes the " +
				"choice, which bosun's next tick follows: only the developer decides that. bosun takes the choice from here.",
			Run: bind(get, Deps.profile),
		},
		Def[ViewInput, ViewOutput]{
			Name: "view", Verb: "view",
			Description: "Read whose records the developer has the dashboard show, the view property of Projects.md: those of a profile of the " +
				"config ([profile.<name>] projects) and those with no project, or none (every project). It is apart from what bosun " +
				"works on (profile), and attention lists what it hides too. A name the config lacks is read as none and returned in " +
				"unknown. With set it makes the choice: only the developer decides that.",
			Run: bind(get, Deps.view),
		},
		Def[PromptSendInput, PromptSendOutput]{
			Name: "prompt_send", Verb: "send",
			Description: "Send a work item's prompt block to the workspace its to= names, as `worklog send` does, " +
				"with the closing line asking it to update the item. The item's tier picks a channel: the weakest model its [tier_minimum] " +
				"allows (default when it has none) with a quota that has headroom, a channel being a harness, the arguments that select the model, and the quota it draws on. " +
				"The prompt goes to the first idle or done agent of that harness and model (matched by name, not kind) there " +
				"whose cwd is in the project's checkout. With none, it spawns one in a new tab there, which " +
				"stays as the session. With no channel at headroom it still sends, and says in warnings which quota is ahead of pace. " +
				"Records the pane, model and harness in the record, unless the record has a ws (a fresh " +
				"dispatch), which it keeps, and leaves the record's state.",
			Run: bind(get, Deps.promptSend),
		},
		Def[TaskDispatchInput, TaskDispatchOutput]{
			Name: "task_dispatch", Verb: "dispatch",
			Description: "Start work on a ref, a GitHub owner/repo#N or a Linear <workspace>/<TEAM>-<N> (whose project is its record's repo, which it must have), a Jira jira:<site>/<KEY>-<N> (whose project is the one that names its Jira project), a private task beadwork:owner/repo/<task> (its record's repo must be that repo), or a work item by id: a batch, which has no ref, or an " +
				"item dispatched as its ref. Mode session (the default) sends the work item's prompt, or /implement <url>, " +
				"to the project's session as prompt_send does, and records the pane on the work item. Mode fresh " +
				"creates or reuses the ref's workspace, named issue-<N>, a Linear issue's or Jira ticket's lowercased key or a private task's lowercased id, or the batch's, named after its item id (jj workspace, else git " +
				"worktree, under dispatch.workspace_root), starts the agent of the channel the item's tier resolves to (as prompt_send picks it; a record that ran before keeps its channel while it has headroom) in a new tab there and prompts it, with /implement <url>, a private task's title, description and comments, or the batch's prompt, " +
				"before the prompt reaches the agent, the record is claimed (IN_PROGRESS, with its pane, model, harness and ws). A batch's members, the records whose batch names it, move to IN_PROGRESS with it, and one that someone else claimed refuses the dispatch. Dispatched fresh " +
				"again, it first closes its previous worker's tab, and refuses while that worker is working or blocked.",
			Run: bind(get, Deps.taskDispatch),
		},
		Def[WorkspaceOpenInput, WorkspaceOpenOutput]{
			Name: "workspace_open", Verb: "workspace",
			Description: "Open the rex workspace of a project that has none, at its checkout and with the label a send would give it, " +
				"without focus, and start nothing in it. A project that has one is left as it is. bosun opens a workspace " +
				"with this a tick before it starts a triage agent there, so the project's shell has time to load.",
			Run: bind(get, Deps.workspaceOpen),
		},
		Def[ClaimInput, ClaimOutput]{
			Name: "claim", Verb: "claim",
			Description: "Take a work item's lock for work started by hand, not dispatched: a ref (owner/repo#N, a Linear <workspace>/<TEAM>-<N>, jira:<site>/<KEY>-<N>, beadwork:owner/repo/<task>) or a record id. In one write it creates the record when the ref has none, titled from the tracker, " +
				"and moves it to IN_PROGRESS with summary ('claimed by hand' when absent), as a dispatch's claim does, with no pane and no workspace. A batch's members move with it. A record that is IN_PROGRESS, DONE or DROPPED " +
				"is refused, with the text of a refused dispatch ('" + vocab.Refused + "'), and nothing is written; so a later dispatch of it is refused as claimed, and bosun's. refresh leaves it IN_PROGRESS.",
			Run: bind(get, Deps.claim),
		},
		Def[PrivateTaskInput, PrivateTaskOutput]{
			Name: "private_task", Verb: "private_task",
			Description: "Write to a project's private tracker (ADR 0017), which agents do through this tool and never " +
				"through bw. Action create: project, title, optional description, type, priority 0-4 and labels; the task " +
				"always gets needs-triage; returns its beadwork:owner/repo/<task> link. Action comment: ref and text. " +
				"Refused for a project with no private = { remote = … }. Never copy a private task's text into a PR, branch " +
				"or commit. Failed syncs come back in warnings.",
			Run: bind(get, Deps.privateTask),
		},
		Def[TicketInput, TicketOutput]{
			Name: "ticket", Verb: "ticket",
			Description: "Read or change a Jira ticket (ADR 0034), which agents do through this tool alone, as only the worklog has the " +
				"site's token. Action read: its text, status, labels and comments. Action comment: text. Actions label and unlabel: label. " +
				"Action close: reason, completed, not_planned or duplicate. The ticket's record must be IN_PROGRESS, or have the pane of " +
				"the agent it was sent to. A ticket's text goes into its own project's repository and nowhere else: never another " +
				"project's record, branch or pull request. refresh moves the ticket's status as its work goes on: no action does",
			Run: bind(get, Deps.ticket),
		},
	}
}

// Register adds every tool to an MCP server.
func Register(s *mcp.Server, ts []Tool) {
	for _, t := range ts {
		t.AddTo(s)
	}
}

// ErrUnknownVerb is returned by RunVerb for a verb no tool has.
var ErrUnknownVerb = errors.New("unknown verb")

// RunVerb runs the tool whose verb is verb on input, writing its JSON output to w.
func RunVerb(ctx context.Context, ts []Tool, verb string, input []byte, w io.Writer) error {
	for _, t := range ts {
		if _, v := t.Names(); v != verb {
			continue
		}
		out, err := t.Call(ctx, input)
		if err != nil {
			return err
		}
		_, err = w.Write(out)
		return err
	}
	return fmt.Errorf("%w %q", ErrUnknownVerb, verb)
}

// Verbs lists the tools' verbs, in order.
func Verbs(ts []Tool) []string {
	out := make([]string, len(ts))
	for i, t := range ts {
		_, out[i] = t.Names()
	}
	return out
}

// vault is the Obsidian vault's directory.
func (d Deps) vault() (string, error) {
	if d.Config.Vault.Repo == "" {
		return "", errors.New("vault.repo is not set: set it in worklog.toml or pass --vault")
	}
	return filepath.Join(d.Config.Vault.Repo, d.Config.Vault.Dir), nil
}

// engine is the note's only writer, for this configuration.
func (d Deps) engine() *engine.Engine {
	return &engine.Engine{Repo: d.Config.Vault.Repo, Dir: d.Config.Vault.Dir, Host: d.Host, Wrote: d.Wrote}
}

// dispatcher starts work on records (spec §9.2). Every dispatcher of the tools is this one.
func (d Deps) dispatcher() dispatch.Dispatcher {
	dd := dispatch.Dispatcher{Config: d.Config, Meter: d.Meter, Engine: d.engine(), Host: d.Host, Exe: d.Exe, ClosingFlags: d.ClosingFlags, Environment: d.Environment, Tracker: d.router(), TempDir: d.TempDir, Machines: d.Machines}
	if d.Beadwork != nil { // a nil *SyncedBeadwork in the interface would not be nil
		dd.Beadwork = d.Beadwork
	}
	return dd
}

// Sender sends prompts to sessions (spec §9.1). `worklog send` sends through the same one as
// the tools.
func (d Deps) Sender() send.Sender {
	return send.Sender{Config: d.Config, Meter: d.Meter, Engine: d.engine(), Host: d.Host, Exe: d.Exe, ClosingFlags: d.ClosingFlags}
}

// today is the clock's date, in UTC.
func (d Deps) today() time.Time { return d.Now().UTC() }
