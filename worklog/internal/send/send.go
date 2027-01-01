// Package send is the one send path to a project's session (spec §9.1, §9.2): the ▶ button
// handler, prompt_send, and task_dispatch's session mode all send through it. It also opens a
// project's workspace on demand (`workspace_open` does that alone), closes the pane of a start
// that is given up on, and holds the agent naming dispatch shares.
//
// Any web page can open the button's obsidian:// URI, so the only inputs are a date and a
// record id, both validated. The prompt text comes from the user's own record (ADR 0021), and
// reaches rex as an argument, never through a shell. The record's tier resolves to a channel
// through config and the quotas' headroom (ADR 0024), and the channel's harness and model pick
// the agent, or one is spawned when none is available (ADR 0011; a triage gets an agent of its
// own, whose tab refresh closes, ADR 0027). Each send records the agent's pane, model and harness
// on the record, through the engine; a dispatch that claims the record (task_dispatch) moves it
// to IN_PROGRESS in that same mutation, before the prompt is typed.
package send

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/firefly-engineering/quartermaster/internal/quota"
	"github.com/firefly-engineering/quartermaster/internal/rex"
	"github.com/firefly-engineering/quartermaster/internal/tracker"
	"github.com/firefly-engineering/quartermaster/worklog/internal/channel"
	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/engine"
	"github.com/firefly-engineering/quartermaster/worklog/internal/hosttools"
	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
	"github.com/firefly-engineering/quartermaster/worklog/internal/publish"
	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
	"github.com/firefly-engineering/quartermaster/worklog/internal/viewmodel"
)

// available are the agent statuses a prompt may be typed into. A working agent would queue
// it behind its turn, and a blocked one shows an approval or question UI that typed text
// could answer.
var available = []string{rex.Idle, rex.Done}

// tool names the recording of a send's pane in the note's commit message.
const tool = "send"

// Sender sends prompts to sessions. The caller resolves every field; nothing here reads the
// environment.
type Sender struct {
	Config       config.Config   // the harnesses, models and projects a prompt routes through
	Meter        quota.Meter     // reads the quotas a tier's channels draw on; the zero Meter reads none
	Engine       *engine.Engine  // the note's only writer, which records each send's pane
	Host         hosttools.Tools // rex, which the send drives
	Exe          string          // this worklog executable's path, which a review's tab and a closing line's note command run; "" falls back to "worklog" in closing lines
	ClosingFlags config.Flags    // when non-zero, the --config and --vault flags a closing line tells the agent to pass to `worklog note` instead of the MCP tools (only when the target vault differs from the default config's)
	// Unattended says nobody chose this send, as for bosun's dispatch: it goes only to an agent
	// still bearing the name a send gave it, never to one started or renamed by hand, whose
	// prompt box may hold what the developer is typing, and labels its tab with
	// Config.Dispatch's prefix for the send's role (triage for KindTriage, implement otherwise).
	// An unattended send of a triage record takes no agent at all: it starts one of its own (agent).
	Unattended bool
}

// Sent is a prompt delivered to a pane, or a review's tab opened.
type Sent struct {
	ID, To, Pane string
	Review       bool               // Pane is the tab of `worklog review`, not an agent's
	Model        string             // the model the agent runs, by its config name; "" for a review
	Harness      string             // the harness it runs through
	Warnings     []string           // one line each: a quota ahead of pace, or a tab rename that failed
	Path         string             // the record the closing line names
	Note         engine.FilesResult // the recording of Pane on the record; zero for a ref with none
}

func (s Sent) String() string {
	if s.Review {
		return fmt.Sprintf("opened a review of %s in %s (%s)", s.ID, s.To, s.Pane)
	}
	out := fmt.Sprintf("sent %s to %s (%s)", s.ID, s.To, s.Pane)
	for _, w := range s.Warnings {
		out += "\nwarning: " + w
	}
	return out
}

// Send sends record id's prompt block to an available agent in the workspace its block names,
// spawned when there is none, and records the agent's pane on the record. A block's
// to=owner/repo names the project, whose workspace is opened if it has none; a bare label names
// the workspace, only looked up. date, YYYY-MM-DD, names the journal of the commit and nothing
// else: a record is not dated. vault is the vault's directory, which must be the configured one.
func (s Sender) Send(ctx context.Context, vault, date, id string) (Sent, error) {
	return s.SendItem(ctx, vault, date, id, "")
}

// SendItem is Send with extra, when not blank, added after the prompt as its own paragraph:
// task_dispatch's instruction.
func (s Sender) SendItem(ctx context.Context, vault, date, id, extra string) (Sent, error) {
	return s.send(ctx, vault, date, id, extra, "")
}

// Claim is SendItem for a dispatch: the record is moved to IN_PROGRESS, with summary, in the
// same mutation that records the pane, before the prompt is typed. A record that is claimed
// already, or finished, is refused (record.Record.CheckClaim) before an agent is picked or
// spawned. If typing the prompt then fails, the record is put back as it was.
func (s Sender) Claim(ctx context.Context, vault, date, id, extra, summary string) (Sent, error) {
	if strings.TrimSpace(summary) == "" {
		return Sent{}, errors.New("a claim needs a summary for the move to IN_PROGRESS")
	}
	return s.send(ctx, vault, date, id, extra, summary)
}

func (s Sender) send(ctx context.Context, vault, date, id, extra, claim string) (Sent, error) {
	if _, err := time.Parse(time.DateOnly, date); err != nil {
		return Sent{}, fmt.Errorf("not a date: %q", date)
	}
	if err := record.CheckID(id); err != nil {
		return Sent{}, fmt.Errorf("not a record id: %q", id)
	}
	if s.Engine == nil || !SameDir(vault, filepath.Join(s.Engine.Repo, s.Engine.Dir)) {
		return Sent{}, fmt.Errorf("vault %s is not the configured one, vault.repo and vault.dir: a send records its pane there", vault)
	}
	store := s.store()
	r, err := store.Get(id)
	if err != nil {
		return Sent{}, err
	}
	// A claim makes the agent the record's worker, which a discussion is not: it needs a prompt.
	act, err := s.action(r)
	if claim != "" {
		act, err = s.promptAction(r)
	}
	if err != nil {
		return Sent{}, err
	}
	if act.review {
		return s.openReview(ctx, date, r)
	}
	text := act.text
	if extra = strings.TrimSpace(extra); extra != "" {
		text += "\n\n" + extra
	}
	p := Prompt{Tier: act.tier, Text: text, Date: date, Item: id, Claim: claim}
	if act.discuss {
		// No prompt block names a workspace: the record's project holds the discussion, else
		// the vault's own checkout does.
		if p.Repo = DiscussionRepo(r); p.Repo == VaultRepo {
			s = s.withVaultProject()
		}
	} else if p.Repo = act.to; !note.ValidRepo(p.Repo) {
		// to=owner/repo names the project, whose workspace deliver resolves, creating it if
		// need be. A bare label names a workspace, only looked up.
		if p.To, err = s.workspace(ctx, act.to); err != nil {
			return Sent{}, err
		}
		if p.Repo, err = s.project(r, act.to); err != nil {
			return Sent{}, err
		}
	}
	if err := s.keepTickets(r, p.Repo); err != nil {
		return Sent{}, err
	}
	p.Checkout = s.Config.Projects.Project(p.Repo).Path
	return s.deliver(ctx, p)
}

// keepTickets refuses to send r to repo's session when r's work is a Jira ticket's, or a batch's with one
// among its members, of another project (ADR 0034): a dispatch adds the ticket's text to the prompt,
// and the agent that r is sent to may read it with the `ticket` tool. A prompt block's to= is free text.
func (s Sender) keepTickets(r *record.Record, repo string) error {
	refs := []tracker.Ref{r.Ref}
	if r.Ref == (tracker.Ref{}) {
		members, err := s.store().List(record.InBatch(r.ID))
		if err != nil {
			return fmt.Errorf("the members of %s: %w", r.ID, err)
		}
		for _, m := range members {
			refs = append(refs, m.Ref)
		}
	}
	for _, ref := range refs {
		if err := s.Config.Projects.CheckRepo(ref, repo); err != nil {
			return fmt.Errorf("%s: not sent to %s's session: %w", r.ID, repo, err)
		}
	}
	return nil
}

// DiscussionTier is the tier whose harness holds a discussion: the one for thinking a record
// through, not for implementing it.
const DiscussionTier = "design"

// VaultRepo is the project a discussion of a record with no project of its own belongs to: a
// stand-in, owner/repo, for the vault's checkout (withVaultProject), whose repo part names the
// workspace and the agent.
const VaultRepo = "worklog/vault"

// action is what a send does for one record.
type action struct {
	text    string // what the agent is told
	tier    string // picks the agent's channel
	to      string // the prompt block's to=; "" for a discussion
	discuss bool   // text is the discussion's, not a prompt block's
	review  bool   // a tab of `worklog review` opens, which has no text
}

// action picks what a send does for record r, by its state: the one place a record's action is
// decided at click time (ADR 0022). A state with a flow of its own takes a case before the
// default, which is the prompt the record carries, or, with none, a discussion.
func (s Sender) action(r *record.Record) (action, error) {
	if r.ToReview() {
		return action{review: true}, nil
	}
	switch r.State {
	case note.InReview:
		// One with no pr has nothing to review, and takes the default.
		if r.Reviewable() {
			return action{review: true}, nil
		}
		return s.defaultAction(r)
	case note.Done, note.Dropped:
		// A finished record keeps a prompt it has, and a discussion would reopen nothing.
		return s.promptAction(r)
	default:
		return s.defaultAction(r)
	}
}

// Verb is what a send of r does, as the dashboard's rows name it: review, discuss or send.
func Verb(r *record.Record) (viewmodel.Verb, error) {
	a, err := Sender{}.action(r)
	switch {
	case err != nil:
		return "", err
	case a.review:
		return viewmodel.VerbReview, nil
	case a.discuss:
		return viewmodel.VerbDiscuss, nil
	}
	return viewmodel.VerbSend, nil
}

// defaultAction is the prompt r carries, or, with none, a discussion.
func (s Sender) defaultAction(r *record.Record) (action, error) {
	if p, err := r.Prompt(); err != nil {
		return action{}, err
	} else if p == nil {
		return s.discussionAction(r)
	}
	return s.promptAction(r)
}

// promptAction is the send of r's prompt block, to its workspace, at r's tier.
func (s Sender) promptAction(r *record.Record) (action, error) {
	text, err := PromptText(r)
	if err != nil {
		return action{}, err
	}
	pb, _ := r.Prompt() // PromptText found it
	return action{text: text, tier: r.Tier, to: pb.To}, nil
}

// discussionAction is the send of a discussion of r: its text, at the design tier.
func (s Sender) discussionAction(r *record.Record) (action, error) {
	return action{text: DiscussionText(r), tier: DiscussionTier, discuss: true}, nil
}

// DiscussionRepo is the project a discussion of r happens in: its repo, else its ref's, else
// VaultRepo.
func DiscussionRepo(r *record.Record) string {
	switch {
	case note.ValidRepo(r.Repo):
		return r.Repo
	case note.ValidRepo(r.Ref.Repo):
		return r.Ref.Repo
	}
	return VaultRepo
}

// withVaultProject is s with VaultRepo's checkout set to the vault's, in a copy of the
// projects: the config is a value the caller keeps.
func (s Sender) withVaultProject() Sender {
	repos := make(map[string]config.Project, len(s.Config.Projects.Repos)+1)
	maps.Copy(repos, s.Config.Projects.Repos)
	repos[VaultRepo] = config.Project{Path: s.Engine.Repo}
	s.Config.Projects.Repos = repos
	return s
}

// DiscussionText is the prompt that opens a discussion of record r, which has no prompt
// block: the record's title, state, kind, summary, ref and body, and the ask to bring up the
// context, propose the next action and record it.
func DiscussionText(r *record.Record) string {
	var b strings.Builder
	b.WriteString("Let's discuss a worklog item that is waiting on me. Bring up its context, propose the next action, and talk it through with me before doing anything.\n\n")
	b.WriteString("Title: " + r.Title + "\n")
	b.WriteString("State: " + r.State.String() + "\n")
	if r.Kind != "" {
		b.WriteString("Kind: " + string(r.Kind) + "\n")
	}
	if r.Summary != "" {
		b.WriteString("Summary: " + r.Summary + "\n")
	}
	if r.Ref != (tracker.Ref{}) {
		b.WriteString("Ref: " + r.Ref.String() + " (" + r.Ref.URL() + ")\n")
	}
	if r.PR != "" {
		b.WriteString("PR: " + r.PR + "\n")
	}
	if len(r.Links) > 0 {
		b.WriteString("Links: " + strings.Join(r.Links, " ") + "\n")
	}
	if body := strings.TrimSpace(r.Body); body != "" {
		b.WriteString("\nNotes:\n" + body + "\n")
	}
	b.WriteString("\nWhen we settle it, update the record through the worklog tools: its state, its summary, and a Part if it is worth one.")
	return b.String()
}

func (s Sender) store() *record.Store { return &record.Store{Engine: s.Engine} }

// Workspace is one workspace: its id, and the label messages and Sent.To name it by.
type Workspace = rex.Workspace

// Prompt is one prompt to a project's session.
type Prompt struct {
	To       Workspace // the project's workspace; resolved from Repo when zero (ProjectWorkspace)
	Repo     string    // the project, owner/repo, which names an agent spawned for it
	Checkout string    // the project's checkout, which the agent's cwd is in
	Tier     string    // the work item's tier, which picks the channel; "" for [tier_minimum] default
	Text     string
	Date     string // the journal's date, which names the commit of the recording
	Item     string // the record the prompt is about, which records the pane; "" for none
	Ref      string // what the closing line names when Item is "", as owner/repo#N
	Claim    string // the summary of the record's move to IN_PROGRESS, which claims it; "" for none

	root string // the initial shell pane of To, when deliver just created it, which a spawn takes
}

// Deliver sends p, for which no prompt block holds the text, as Send sends a block's: to an
// available agent of p's harness, closed with the line asking it to update p's item, or p's
// ref when it has none (Closing). With no To, it goes to the project's workspace,
// created if need be (ProjectWorkspace). Sent.ID is p's item, or its ref when it has none.
func (s Sender) Deliver(ctx context.Context, p Prompt) (Sent, error) {
	p.Text = strings.TrimSpace(p.Text)
	if p.Repo == "" || p.Text == "" {
		return Sent{}, fmt.Errorf("a prompt needs a project and a text: repo %q, text %q", p.Repo, p.Text)
	}
	if p.Item != "" {
		if err := record.CheckID(p.Item); err != nil {
			return Sent{}, fmt.Errorf("not a record id: %q", p.Item)
		}
	}
	if p.To.Label == "" {
		p.To.Label = p.To.ID
	}
	sent, err := s.deliver(ctx, p)
	if p.Item == "" {
		sent.ID = p.Ref
	}
	return sent, err
}

// Closing is the line that ends every prompt sent, asking the agent to record its outcome on
// what, as Item(id) or `owner/repo#N`, in the file at path: the record's, or the ref's.
// When flags is non-zero, the line also tells the agent to run every worklog operation for
// this item, reads included, through `<exe> note` carrying those flags (falling back to
// `worklog` when exe is "") rather than the worklog MCP tools, which run on their own config.
func Closing(what, path, exe string, flags config.Flags) string {
	line := ClosingLead + what + " in " + path + ". Record the outcome and refresh Next."
	if flags == (config.Flags{}) {
		return line
	}
	cmd := shellLine(append([]string{cmp.Or(exe, "worklog")}, flags.Command("note")...))
	return line + " Run every worklog operation for this item, reads included, through `" + cmd + "`, not the worklog MCP tools."
}

// shellLine formats words as a POSIX shell command line: each word not plainly safe is
// single-quoted.
func shellLine(words []string) string {
	q := make([]string, len(words))
	for i, w := range words {
		if w != "" && !strings.ContainsFunc(w, func(r rune) bool { return !safeShellRune(r) }) {
			q[i] = w
			continue
		}
		q[i] = "'" + strings.ReplaceAll(w, "'", `'\''`) + "'"
	}
	return strings.Join(q, " ")
}

func safeShellRune(r rune) bool {
	return r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("-_=+:,./@%", r)
}

// NoPush tells a sandboxed agent, worker or reviewer, that publishing is not its own: without it,
// a skill or the developer's rules send it to push with a token that only reads.
const NoPush = "Do not push, do not open or edit a pull request, and do not ask for more access: " +
	"the GitHub token here only reads. This overrides any instruction to push or open a pull request, above, in a skill or in the developer's rules. "

// ClosingSandboxed ends the prompt of a sandboxed fresh dispatch (ADR 0025), which has
// no worklog tool: the worker commits, writes its report file and stops. The report is read by
// refresh as hostile input (spec §9.2); the file is never committed. It names no tool of the
// worklog.
func ClosingSandboxed() string {
	return "When this is done, commit your work, leaving `" + publish.ReportDir + "/` out of every commit. " +
		NoPush + "Once your report is written, your work is published from outside. " +
		publish.ReportFormat() + " Then stop."
}

// ClosingLead starts every closing line (Closing), whatever it names: refresh ends a reply at
// the next one.
const ClosingLead = "When this is done, update the worklog with the worklog skill: "

// deliver sends p to the agent its harness picks, and records the agent's pane on p's record,
// unless the record's marker records a fresh dispatch (ws), whose pane it leaves as it is. A
// claiming p (Claim) writes the claim with the marker before the prompt is typed.
func (s Sender) deliver(ctx context.Context, p Prompt) (Sent, error) {
	if s.Engine == nil {
		return Sent{}, fmt.Errorf("no vault to record the send in")
	}
	if !note.IsDate(p.Date) {
		return Sent{}, fmt.Errorf("not a date: %q", p.Date)
	}
	if p.Checkout == "" {
		return Sent{}, fmt.Errorf("no checkout for %s's session: set projects.root, or projects.%q.path", p.Repo, p.Repo)
	}
	// A record that ran before keeps its channel while it has headroom. One that does not read
	// is no bar to a send, except to a claim, which needs it.
	var rec *record.Record
	var prev channel.Previous
	if p.Item != "" {
		switch r, err := s.store().Get(p.Item); {
		case err == nil:
			if p.Claim != "" {
				if err := claimable(r); err != nil {
					return Sent{}, err
				}
			}
			rec = r
			prev = channel.Previous{Model: r.Model, Harness: r.Harness}
		case p.Claim != "":
			return Sent{}, err
		}
	}
	res, err := s.channel().Tier(ctx, p.Repo, p.Tier, prev)
	if err != nil {
		return Sent{}, err
	}
	if p.To.ID == "" {
		if p.To, p.root, err = ProjectWorkspace(ctx, s.client(), s.Config.Projects, p.Repo); err != nil {
			return Sent{}, err
		}
	}
	a, spawned, err := s.agent(ctx, p, rec, res)
	if err != nil {
		return Sent{}, err
	}
	// A triage's agent sent its answer runs what it was started on, whatever res says now.
	if !spawned && s.ownAgent(rec) {
		res = s.channelOfAgent(p.Repo, a)
	}
	path := s.store().Path(p.Item)
	what := p.Ref
	if p.Item != "" {
		what = Item(p.Item)
	} else {
		path = filepath.Join(s.Engine.Repo, s.Engine.Dir, record.Dir)
	}
	sent := Sent{ID: p.Item, To: p.To.Label, Pane: a.Pane, Path: path, Model: res.Model, Harness: res.HarnessName}
	if w := res.Warning(); w != "" {
		sent.Warnings = []string{w}
	}
	// A triage's own agent that is never told anything would be nobody's: each retry starts
	// another, and no record holds its pane. A workspace's initial pane stays.
	closeUntold := func(err error) error {
		if !spawned || !s.ownAgent(rec) || p.root != "" {
			return err
		}
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupPatience)
		defer cancel()
		if cerr := closeOpened(ctx, s.client(), a.Pane); cerr != nil {
			return fmt.Errorf("%w; its tab, pane %s, is left in place: %v", err, a.Pane, cerr)
		}
		return err
	}
	var undo func() error
	if p.Item != "" && p.Claim != "" {
		// The claim and the pane are one mutation, written before anything is typed: a refusal
		// leaves the prompt unsent, and a record claimed means a worker was about to be told.
		var prev []*record.Record
		sent.Note, prev, err = s.record(ctx, p, a.Pane, res)
		if err != nil {
			return sent, closeUntold(fmt.Errorf("agent %s is ready in pane %s, but %s is not claimed: %w", a.Name, a.Pane, p.Item, err))
		}
		undo = func() error { return s.store().Unclaim(ctx, p.Date, tool, prev) }
	}
	prompt := res.Harness.Prompt
	if s.Unattended {
		prompt = res.Harness.UnattendedPrompt
	}
	if err := s.client().AgentPrompt(ctx, a.Pane, prompt(p.Text)+"\n\n"+Closing(what, path, s.Exe, s.ClosingFlags)); err != nil {
		if undo != nil {
			if uerr := undo(); uerr != nil {
				err = fmt.Errorf("%w; %s is still claimed: %v", err, p.Item, uerr)
			}
		}
		return Sent{}, closeUntold(err)
	}
	if rec != nil {
		if w := s.relabelTab(ctx, p.Repo, a, rec); w != "" {
			sent.Warnings = append(sent.Warnings, w)
		}
	}
	if p.Item == "" || p.Claim != "" {
		return sent, nil
	}
	sent.Note, _, err = s.record(ctx, p, a.Pane, res)
	if err != nil {
		return sent, fmt.Errorf("prompted pane %s, but it is not recorded on %s: %w", a.Pane, p.Item, err)
	}
	return sent, nil
}

// record writes the pane of a send on p's record, with the model and harness of the channel it
// ran on, and the claim when p has one, in one mutation. It returns the records a claim
// moved, a batch's members included, as they were.
func (s Sender) record(ctx context.Context, p Prompt, pane string, on channel.Resolved) (engine.FilesResult, []*record.Record, error) {
	var prev []*record.Record
	res, err := s.store().Mutate(ctx, p.Date, tool, func(tx *record.Tx) (string, error) {
		r, err := tx.Get(p.Item)
		if err != nil {
			return "", err
		}
		if p.Claim != "" {
			if err := claimable(r); err != nil {
				return "", err
			}
			prev, err = tx.Claim(p.Item, p.Claim, p.Date, func(r *record.Record) {
				r.SetPane(pane, "")
				r.Model, r.Harness, r.HarnessVersion = on.Model, on.HarnessName, ""
				r.Unattended = s.Unattended
				r.StartRun()
			})
			return "claim " + p.Item + " to pane " + pane, err
		}
		// A fresh dispatch's worker stays the record's agent: replacing its marker would
		// orphan its tab and checkout, which refresh closes and removes by the marker, and its
		// model and harness are the worker's.
		if r.WS == "" {
			r.SetPane(pane, "")
			r.Model, r.Harness, r.HarnessVersion = on.Model, on.HarnessName, ""
			r.Unattended = s.Unattended
		}
		if err := tx.Update(r); err != nil {
			return "", err
		}
		return "send " + p.Item + " to pane " + pane, nil
	})
	return res, prev, err
}

// claimable reports why a session send cannot claim r: it is claimed or finished already, or it
// holds a fresh dispatch's checkout, which a session's pane would orphan.
func claimable(r *record.Record) error {
	if err := r.CheckClaim(); err != nil {
		return err
	}
	if r.WS != "" {
		return fmt.Errorf("%s has a fresh dispatch's checkout at %s: a session send would leave it orphaned, so dispatch it fresh", r.ID, r.WS)
	}
	return nil
}

// Item names record id in the closing line, as Closing's what: `work item <id>`.
func Item(id string) string { return "work item " + id }

// PromptTag is the start of the closing line about record id, up to the record's path: the part
// of Closing(Item(id), path, exe, flags) before the path. refresh finds an agent's reply to the prompt
// after it.
func PromptTag(id string) string { return ClosingLead + Item(id) + " in " }

// PromptText is the text of record r's prompt block, dedented and trimmed. It fails when the
// record has none, or an empty one.
func PromptText(r *record.Record) (string, error) {
	p, err := r.Prompt()
	if err != nil {
		return "", err
	}
	if p == nil {
		return "", fmt.Errorf("%s has no prompt block: item_upsert writes one", r.ID)
	}
	text := Text(p)
	if text == "" {
		return "", fmt.Errorf("the prompt block of %s needs to= and a body", r.ID)
	}
	return text, nil
}

// Text is the text p sends: its body, dedented and trimmed.
func Text(p *note.Prompt) string { return strings.TrimSpace(dedent(p.Body)) }

// dedent removes the leading spaces and tabs every non-blank line shares, and empties lines
// of only spaces and tabs, as Python's textwrap.dedent does.
func dedent(s string) string {
	lines := strings.Split(s, "\n")
	margin, first := "", true
	for i, l := range lines {
		lead := l[:len(l)-len(strings.TrimLeft(l, " \t"))]
		if lead == l {
			lines[i] = ""
			continue
		}
		if first {
			margin, first = lead, false
			continue
		}
		k := 0
		for k < len(margin) && k < len(lead) && margin[k] == lead[k] {
			k++
		}
		margin = margin[:k]
	}
	for i, l := range lines {
		lines[i] = strings.TrimPrefix(l, margin)
	}
	return strings.Join(lines, "\n")
}

// workspace is the one workspace labelled label, among those rex lists (labelled).
func (s Sender) workspace(ctx context.Context, label string) (Workspace, error) {
	spaces, err := s.client().WorkspaceList(ctx)
	if err != nil {
		return Workspace{}, err
	}
	ws, n := labelled(spaces, label)
	if n != 1 {
		return Workspace{}, fmt.Errorf("%d workspaces labelled %q", n, label)
	}
	return ws, nil
}

// project is the owner/repo whose session is in the workspace label names, for record r: the
// project whose workspace override is label, else the record's own project, or its ref's, whose
// repo is named label and has no override.
func (s Sender) project(r *record.Record, label string) (string, error) {
	var set []string
	for repo := range s.Config.Projects.Repos {
		if s.Config.Projects.Project(repo).Workspace == label {
			set = append(set, repo)
		}
	}
	slices.Sort(set)
	switch len(set) {
	case 0:
	case 1:
		return set[0], nil
	default:
		return "", fmt.Errorf("projects %s each set workspace %q", strings.Join(set, ", "), label)
	}
	repos := []string{r.Repo}
	if r.Ref != (note.Ref{}) {
		repos = append(repos, r.Ref.Repo)
	}
	for _, repo := range repos {
		_, name, _ := strings.Cut(repo, "/")
		ws := s.Config.Projects.Project(repo).Workspace
		if repo != "" && (ws == label || ws == "" && name == label) {
			return repo, nil
		}
	}
	return "", fmt.Errorf("no project's session is in workspace %q: set projects.\"<owner>/<repo>\".workspace = %q", label, label)
}

// channel is the resolver of a tier to a channel, over s's config and meter.
func (s Sender) channel() channel.Resolver {
	return channel.Resolver{Config: s.Config, Meter: s.Meter}
}

// agent is the agent p goes to on channel res, and whether it was spawned for p: the first in
// `agent list` order in p's workspace, of res's harness and model (Matches), idle or done, whose
// cwd is p's checkout or under it. A fresh dispatch's agent works in a checkout of its own, so it
// is never picked. With none available, busy ones of the channel included, it spawns one. An
// Unattended send takes only an agent named for the channel (ChannelOf), never one started by
// hand. So does any send in a project tracked in Jira, whose tickets' text goes only to the accounts
// of its perimeter (ADR 0034): nobody knows which account an agent started by hand is logged in to.
//
// A triage has an agent of its own (ADR 0027): a triage's agent (IsTriageAgent) takes no prompt
// but its own record's, and an unattended send of a triage record (ownAgent) takes no other
// agent. It goes back to the one in the record's pane while the record is WAITING on an answer,
// and else spawns.
func (s Sender) agent(ctx context.Context, p Prompt, rec *record.Record, res channel.Resolved) (a rex.Agent, spawned bool, err error) {
	agents, err := s.client().AgentList(ctx)
	if err != nil {
		return rex.Agent{}, false, err
	}
	usable := func(a rex.Agent) bool {
		return a.Workspace == p.To.ID && slices.Contains(available, a.Status) && InCheckout(p.Checkout, a.Cwd)
	}
	own := ""
	if rec != nil && rec.Kind == record.KindTriage && rec.WS == "" {
		own = rec.Pane
	}
	if s.ownAgent(rec) {
		// The channel it started on holds: its context is the triage's, whatever the quotas say now.
		if own != "" && rec.State == note.Waiting {
			for _, a := range agents {
				if a.Pane == own && usable(a) && IsTriageAgent(s.Config, p.Repo, a) {
					return a, false, nil
				}
			}
		}
	} else {
		namedOnly := s.Unattended || s.Config.Projects.Project(p.Repo).Jira != nil
		for _, a := range agents {
			if !usable(a) || !Matches(s.Config, p.Repo, a, res) || IsTriageAgent(s.Config, p.Repo, a) && a.Pane != own {
				continue
			}
			if _, _, named := ChannelOf(s.Config, p.Repo, a); namedOnly && !named {
				continue
			}
			return a, false, nil
		}
	}
	a, err = s.spawn(ctx, p, rec, res, agents)
	return a, err == nil, err
}

// channelOfAgent is the channel a was started on, as its name says (ChannelOf, named).
func (s Sender) channelOfAgent(repo string, a rex.Agent) channel.Resolved {
	h, m, _ := ChannelOf(s.Config, repo, a)
	res := channel.Resolved{Model: m, HarnessName: h, Harness: s.Config.Harness[h]}
	for _, model := range s.Config.Models {
		if i := slices.IndexFunc(model.Channels, func(c config.Channel) bool { return c.Harness == h }); model.Name == m && i >= 0 {
			res.Channel = model.Channels[i]
		}
	}
	return res
}

// ownAgent reports whether a send about rec goes to an agent of rec's own: an unattended one of
// a triage.
func (s Sender) ownAgent(rec *record.Record) bool {
	return s.Unattended && rec != nil && rec.Kind == record.KindTriage
}

// spawn starts an agent on channel res for p, and returns it: in the initial shell pane of p's
// workspace when deliver just created it, else in a new tab of the workspace at its checkout,
// without focus. It is named the first free `<repo>-<harness>-<model>` among live, all of rex's
// agents (AgentName), which is how a later send knows its harness and model; a triage's own
// agent is `<repo>-triage-<harness>-<model>`. The tool never closes a session's agent, which
// keeps its warm context; refresh closes a triage's.
func (s Sender) spawn(ctx context.Context, p Prompt, rec *record.Record, res channel.Resolved, live []rex.Agent) (rex.Agent, error) {
	taken := make([]string, len(live))
	for i, a := range live {
		taken[i] = a.Name
	}
	_, repo, _ := strings.Cut(p.Repo, "/")
	suffix := res.Suffix()
	if s.ownAgent(rec) {
		suffix = triageSuffix(suffix)
	}
	agent := AgentName(repo, suffix, taken)
	if p.root != "" {
		if err := agentStart(ctx, s.client(), agent, res.Harness.Program(), p.root, res.Argv()); err != nil {
			return rex.Agent{}, fmt.Errorf("%w; workspace %q was created for it", err, p.To.Label)
		}
		return rex.Agent{Name: agent, Kind: res.Harness.Kind, Workspace: p.To.ID, Pane: p.root, Cwd: p.Checkout}, nil
	}
	pane, err := Start(ctx, s.client(), res.Harness, res.Argv(), p.To.ID, p.Checkout, agent, s.tabLabel(rec, agent))
	if err != nil {
		return rex.Agent{}, err
	}
	return rex.Agent{Name: agent, Kind: res.Harness.Kind, Workspace: p.To.ID, Pane: pane, Cwd: p.Checkout}, nil
}

// Start starts harness h's agent with args, named name, in a new tab of workspace ws at cwd,
// labelled tabLabel, without taking focus, and returns the tab's pane. args are the harness's
// own followed by its channel's (channel.Resolved.Argv). over is rex.Client.AgentStart's: what
// on the screen ends the wait early. A start that is given up on closes the tab it opened, and
// is a *GivenUp. A session's spawn and a fresh dispatch both start their agents here.
func Start(ctx context.Context, c rex.Client, h config.Harness, args []string, ws, cwd, name, tabLabel string, over ...func(screen []byte) error) (pane string, err error) {
	if pane, err = c.TabCreate(ctx, ws, cwd, tabLabel); err != nil {
		return "", err
	}
	if err := agentStart(ctx, c, name, h.Program(), pane, args, over...); err != nil {
		return "", err
	}
	return pane, nil
}

// GivenUp is an agent start that was given up on, and what became of the pane opened for it.
type GivenUp struct {
	Err  error  // why the agent did not start
	Pane string // the pane opened for it
	Left error  // why the pane could not be closed; nil once it is
}

func (g *GivenUp) Error() string {
	if g.Left != nil {
		return fmt.Sprintf("%v; its tab, pane %s, is left in place: %v", g.Err, g.Pane, g.Left)
	}
	return fmt.Sprintf("%v; its tab, pane %s, is closed", g.Err, g.Pane)
}

func (g *GivenUp) Unwrap() error { return g.Err }

// cleanupPatience bounds the closing of a given-up start's pane, which a cancelled send still does.
const cleanupPatience = 10 * time.Second

// agentStart is rex.Client.AgentStart in pane, which this send or dispatch opened for the agent:
// a failure closes it, and is a *GivenUp.
func agentStart(ctx context.Context, c rex.Client, name, program, pane string, args []string, over ...func(screen []byte) error) error {
	err := c.AgentStart(ctx, name, program, pane, args, over...)
	if err == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupPatience)
	defer cancel()
	// What the wait did not see on the screen is read once more, before the screen goes.
	if len(over) > 0 {
		if screen, rerr := c.AgentRead(ctx, pane, rex.StartLines); rerr == nil {
			for _, check := range over {
				if found := check(screen); found != nil {
					err = found
					break
				}
			}
		}
	}
	return &GivenUp{Err: err, Pane: pane, Left: closeOpened(ctx, c, pane)}
}

// closeOpened closes the tab of pane, opened for an agent that did not start. A tab that holds
// another pane too stays: it is not only ours.
//
// shortcut: rex's call to close one pane of a tab is not used; add it to package rex if a tab
// split while its agent starts ever needs it.
func closeOpened(ctx context.Context, c rex.Client, pane string) error {
	tab, panes, err := c.TabOf(ctx, pane)
	switch {
	case rex.Code(err) == rex.PaneNotFound:
		return nil
	case err != nil:
		return err
	case len(panes) != 1:
		return errors.New("its tab holds other panes")
	}
	if err := c.TabClose(ctx, tab); rex.Code(err) != rex.TabNotFound {
		return err
	}
	return nil
}

// Within reports whether dir is root or under it, both absolute, by whole path components once
// cleaned: /a/b/c is within /a/b, and /a/bc is not.
func Within(root, dir string) bool {
	if !filepath.IsAbs(root) || !filepath.IsAbs(dir) {
		return false
	}
	rel, err := filepath.Rel(filepath.Clean(root), filepath.Clean(dir))
	return err == nil && filepath.IsLocal(rel)
}

// InCheckout is Within, also tried with root's symlinks resolved: rex reports a pane's cwd as
// the kernel has it, so a checkout configured through a symlink, as /tmp on macOS, holds it
// only once resolved.
func InCheckout(root, dir string) bool {
	if Within(root, dir) {
		return true
	}
	real, err := filepath.EvalSymlinks(root)
	return err == nil && real != root && Within(real, dir)
}

// SameDir reports whether a and b name one existing directory, through symlinks.
func SameDir(a, b string) bool {
	fa, err := os.Stat(a)
	if err != nil {
		return false
	}
	fb, err := os.Stat(b)
	return err == nil && fa.IsDir() && os.SameFile(fa, fb)
}

// client is the rex client the send calls rex through.
func (s Sender) client() rex.Client { return s.Host.Rex }

// tabLabel applies Config.Dispatch's prefix for rec's role to label when s is Unattended.
func (s Sender) tabLabel(rec *record.Record, label string) string {
	if !s.Unattended {
		return label
	}
	role := config.RoleImplement
	if rec != nil && rec.Kind == record.KindTriage {
		role = config.RoleTriage
	}
	return UnattendedTabLabel(s.Config.Dispatch, role, label)
}

// relabelTab renames a's tab to rec when a is an agent quartermaster spawned (ChannelOf named)
// and its tab holds no other pane. A failure is returned as a warning line, never as an error:
// the prompt is already delivered, and nothing reads the tab's label back.
func (s Sender) relabelTab(ctx context.Context, repo string, a rex.Agent, rec *record.Record) string {
	if _, _, named := ChannelOf(s.Config, repo, a); !named {
		return ""
	}
	label := s.tabLabel(rec, TabLabel(rec))
	if label == "" {
		return ""
	}
	tab, panes, err := s.client().TabOf(ctx, a.Pane)
	if err != nil {
		return fmt.Sprintf("renaming tab of %s: %v", a.Pane, err)
	}
	if tab == "" || len(panes) != 1 {
		return ""
	}
	if err := s.client().TabRename(ctx, tab, label); err != nil {
		return fmt.Sprintf("renaming tab %s: %v", tab, err)
	}
	return ""
}
