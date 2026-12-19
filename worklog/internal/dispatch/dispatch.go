// Package dispatch starts work on a ref or a work item (spec §9.2): task_dispatch's logic.
//
// Mode session prompts the project's session through package send, the path of
// `worklog send`, which records the prompted pane on the work item. Mode fresh gives the ref,
// or a batch, a workspace of its own (ADR 0004), starts an agent there under rex, then
// records the agent's pane and workspace on the work item and moves it to IN_PROGRESS, through
// the engine. Dispatched fresh again, as after an escalation, it reuses the workspace, and
// first closes its previous agent's tab under the guards refresh closes a finished one's with
// (CloseTab), or refuses while that agent runs. It finds it by the item's marker and, for an item
// with none, by the name it is about to give the new agent.
//
// The order is the failure contract: workspace, then agent, then note. A workspace that fails
// partway is removed, never one that was there before. A rex failure leaves
// the workspace in place and the item as it was; a note failure after the agent started
// reports the pane, so the user can record it by hand.
//
// Like every package but main, this one reads neither the environment nor the cwd: the
// Dispatcher carries the configuration, the executables' paths and their environment.
package dispatch

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/firefly-engineering/quartermaster/internal/tracker"
	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/engine"
	"github.com/firefly-engineering/quartermaster/worklog/internal/note"
	"github.com/firefly-engineering/quartermaster/worklog/internal/send"
)

// The modes.
const (
	Session = "session" // prompt the project's session; the default
	Fresh   = "fresh"   // a new workspace and a new agent
)

// tool names the mutation in the note's commit message.
const tool = "task_dispatch"

// summary is the one a fresh dispatch writes on the item it moves to IN_PROGRESS.
const summary = "dispatched to a fresh agent"

// Dispatcher dispatches refs and work items. The caller resolves every field.
type Dispatcher struct {
	Config       config.Config
	Engine       *engine.Engine // the note's only writer
	Rex, JJ, Git string         // the executables' paths; "" when not found
	Env          []string       // their environment
	// Beadwork reads a private task for a fresh dispatch's prompt (ADR 0017); nil when no project
	// has a private tracker, which a beadwork ref's dispatch reports.
	Beadwork tracker.Tracker
}

// Result is a dispatch's outcome.
type Result struct {
	Ref       string // the ref; "" for a batch
	Mode      string
	Item      string // the work item; "" when a ref has none (session only)
	Path      string // the note's path
	To        string // the workspace label prompted
	Pane      string // the pane prompted
	Workspace string // fresh: the ref's or the batch's workspace
	Reused    bool   // fresh: the workspace existed already
	Closed    string // fresh: the tab of the item's previous worker, closed first; "" for none
	Note      engine.Result
}

// Dispatch starts work on ref, whose work item, if any, is in the note of date, in mode
// (Session when ""). instruction, when not blank, is added to the prompt.
func (d Dispatcher) Dispatch(ctx context.Context, date string, ref note.Ref, mode, instruction string) (Result, error) {
	return d.dispatch(ctx, date, mode, instruction, func(n *note.Note) (job, error) {
		it, err := item(n, ref)
		if err != nil {
			return job{}, err
		}
		repo, err := projectOf(n, ref, it)
		return job{ref: &ref, repo: repo, item: it}, err
	})
}

// DispatchItem starts work on work item id, in the note of date, as Dispatch does. An item
// with a ref is dispatched as its ref. A batch, an item with none, is dispatched in its
// project's section, with its prompt; its fresh workspace, jj workspace, git branch and agent
// are named after id.
func (d Dispatcher) DispatchItem(ctx context.Context, date, id, mode, instruction string) (Result, error) {
	return d.dispatch(ctx, date, mode, instruction, func(n *note.Note) (job, error) {
		it := n.Item(id)
		if it == nil {
			return job{}, fmt.Errorf("no work item ^%s", id)
		}
		if s, ok := note.StateOf(it.Icon); ok && (s == note.Done || s == note.Dropped) {
			return job{}, fmt.Errorf("^%s is %s", it.ID, s)
		}
		if it.Ref != "" {
			ref, err := note.ParseRef(it.Ref, "")
			if err != nil {
				return job{ref: &ref, item: it}, err
			}
			repo, err := projectOf(n, ref, it)
			return job{ref: &ref, repo: repo, item: it}, err
		}
		switch {
		case it.Prompt == nil || send.Text(it.Prompt) == "":
			return job{}, fmt.Errorf("^%s has no ref and no prompt to start it with: item_upsert its prompt", id)
		case strings.HasPrefix(id, "-") || strings.HasPrefix(id, wsPrefix):
			return job{}, fmt.Errorf("^%s names a batch's workspace and branch, so it cannot start with - or %s", id, wsPrefix)
		}
		if repo := sectionOf(n, it); repo != "" {
			return job{repo: repo, item: it}, nil
		}
		return job{}, fmt.Errorf("^%s is in no project section", id)
	})
}

// dispatch starts work on the job find picks from the note of date.
func (d Dispatcher) dispatch(ctx context.Context, date, mode, instruction string, find func(*note.Note) (job, error)) (Result, error) {
	if mode == "" {
		mode = Session
	}
	if mode != Session && mode != Fresh {
		return Result{}, fmt.Errorf("mode %q: want %s or %s", mode, Session, Fresh)
	}
	if !note.IsDate(date) {
		return Result{}, fmt.Errorf("not a date: %q, want YYYY-MM-DD", date)
	}
	path := filepath.Join(d.Engine.Repo, d.Engine.Dir, date+".md")
	src, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) || err == nil && note.Empty(src) {
		return Result{}, fmt.Errorf("no note %s: day_open creates today's", path)
	}
	if err != nil {
		return Result{}, err
	}
	n, _ := note.Parse(src) // a write refuses a note that does not parse; finding the item need not
	j, err := find(n)
	if err != nil {
		return Result{}, err
	}
	res := Result{Mode: mode, Path: path}
	if j.ref != nil {
		res.Ref = j.ref.String()
	}
	if j.item != nil {
		res.Item = j.item.ID
	}
	if mode == Session {
		return d.session(ctx, date, j, instruction, res)
	}
	return d.fresh(ctx, date, j, instruction, res)
}

// job is what a dispatch starts work on: a ref and its work item, if any, or a batch, a work
// item with no ref.
type job struct {
	ref  *note.Ref  // nil for a batch
	repo string     // the project, owner/repo
	item *note.Item // nil for a ref with none
}

// name names a fresh dispatch's workspace directory, jj workspace and git branch: issue-<N>,
// a Linear issue's lowercased identifier (eng-412), a beadwork task's id lowercased (bw-a1b2), or
// a batch's item id.
func (j job) name() string {
	switch {
	case j.ref == nil:
		return j.item.ID
	case j.ref.Linear():
		return linearName(*j.ref)
	case j.ref.Beadwork():
		return tracker.TaskName(j.ref.Task)
	}
	return wsPrefix + strconv.Itoa(j.ref.N)
}

// suffix ends the name of a fresh dispatch's agent, `<repo>-<suffix>`: the issue's number, a
// Linear issue's lowercased identifier, a beadwork task's id lowercased, or a batch's item id.
func (j job) suffix() string {
	switch {
	case j.ref == nil:
		return j.item.ID
	case j.ref.Linear():
		return linearName(*j.ref)
	case j.ref.Beadwork():
		return tracker.TaskName(j.ref.Task)
	}
	return strconv.Itoa(j.ref.N)
}

// linearName is a Linear issue's identifier, lowercased: eng-412. Linear's own branch names
// carry it so (ADR 0013), and its GitHub integration links a PR from it.
func linearName(ref note.Ref) string {
	return strings.ToLower(ref.Team + "-" + strconv.Itoa(ref.N))
}

// sectionOf is the project, owner/repo, whose section of n holds it; "" when none does.
func sectionOf(n *note.Note, it *note.Item) string {
	for _, p := range n.Projects {
		if it.Start >= p.Start && it.Start < p.End {
			return p.Repo
		}
	}
	return ""
}

// projectOf is the project ref's work is done in: a GitHub ref's repo, a Linear ref's the
// project whose section holds its work item, which a Linear ref must have (ADR 0013). A beadwork
// ref names its repo, and its item, if the note has one, must sit in that project's section: a
// private task is dispatched where it lives (ADR 0017).
func projectOf(n *note.Note, ref note.Ref, it *note.Item) (string, error) {
	if ref.Beadwork() {
		if it != nil {
			if repo := sectionOf(n, it); repo != ref.Repo {
				return "", fmt.Errorf("^%s, the work item of %s, is in the section of %q: move it into %s's", it.ID, ref, repo, ref.Repo)
			}
		}
		return ref.Repo, nil
	}
	if !ref.Linear() {
		return ref.Repo, nil
	}
	if it == nil {
		return "", fmt.Errorf("no work item for %s: a Linear ref belongs to the project whose section holds its item, so item_upsert it in one first", ref)
	}
	if repo := sectionOf(n, it); repo != "" {
		return repo, nil
	}
	return "", fmt.Errorf("^%s, the work item of %s, is in no project section: move it into one", it.ID, ref)
}

// prompt starts a fresh dispatch's work: `/implement <url>`, a private task's text (see
// privatePrompt), or a batch's own prompt, with instruction after it.
func (d Dispatcher) prompt(ctx context.Context, j job, instruction string) (string, error) {
	if j.ref != nil && j.ref.Beadwork() {
		return d.privatePrompt(ctx, *j.ref, instruction)
	}
	if j.ref != nil {
		return implement(*j.ref, j.publish(*j.ref)+instructionTail(instruction)), nil
	}
	text := send.Text(j.item.Prompt)
	if instruction = strings.TrimSpace(instruction); instruction != "" {
		text += "\n\n" + instruction
	}
	return text, nil
}

// item is ref's one open work item in n, or nil when it has none.
func item(n *note.Note, ref note.Ref) (*note.Item, error) {
	items := n.ItemsByRef(ref)
	switch len(items) {
	case 0:
		return nil, nil
	case 1:
	default:
		ids := make([]string, len(items))
		for i, it := range items {
			ids[i] = "^" + it.ID
		}
		return nil, fmt.Errorf("%s names %d work items: %s", ref, len(items), strings.Join(ids, ", "))
	}
	it := items[0]
	if s, ok := note.StateOf(it.Icon); ok && (s == note.Done || s == note.Dropped) {
		return nil, fmt.Errorf("^%s, the work item of %s, is %s", it.ID, ref, s)
	}
	return it, nil
}

// session sends the item's prompt to its workspace, or `/implement <url>` to the project's, as
// `worklog send` does: to an available agent of the item's harness, whose pane the item records.
// A batch always has a prompt, so only a ref reaches the second.
func (d Dispatcher) session(ctx context.Context, date string, j job, instruction string, res Result) (Result, error) {
	ref, it := j.ref, j.item
	s := send.Sender{Config: d.Config, Engine: d.Engine, Rex: d.Rex, Env: d.Env}
	var sent send.Sent
	var err error
	if it != nil && it.Prompt != nil {
		sent, err = s.SendItem(ctx, filepath.Dir(res.Path), date, it.ID, instruction)
	} else {
		p := send.Prompt{
			Repo: j.repo, Checkout: d.Config.Projects.Project(j.repo).Path,
			Text: implement(*ref, instruction), Date: date, Ref: ref.String(),
		}
		if it != nil {
			p.Tier, p.Item = it.Tier, it.ID
		}
		sent, err = s.Deliver(ctx, p)
	}
	if err != nil {
		return Result{}, err
	}
	res.To, res.Pane, res.Note = sent.To, sent.Pane, sent.Note
	return res, nil
}

// fresh creates or reuses the job's workspace, starts an agent of the harness the item's tier
// routes to in it, and records both on the item.
func (d Dispatcher) fresh(ctx context.Context, date string, j job, instruction string, res Result) (Result, error) {
	it := j.item
	if it == nil {
		return Result{}, fmt.Errorf("no work item for %s in %s: a fresh dispatch records its agent on one, so item_upsert it first", j.ref, res.Path)
	}
	if from, _ := note.StateOf(it.Icon); from != note.InProgress {
		if err := note.Transition(from, note.InProgress, summary); err != nil {
			return Result{}, fmt.Errorf("^%s: %w", it.ID, err)
		}
	}
	checkout := d.Config.Projects.Project(j.repo).Path
	_, harness := d.Config.HarnessFor(it.Tier)
	switch {
	case checkout == "":
		return Result{}, fmt.Errorf("neither projects.root nor projects.%q.path is set: a fresh dispatch needs the checkout", j.repo)
	case harness.Kind == "":
		return Result{}, fmt.Errorf("[tiers] routes ^%s to no harness: a fresh dispatch needs the program to start", it.ID)
	case d.Config.Dispatch.WorkspaceRoot == "":
		return Result{}, errors.New("dispatch.workspace_root is not set")
	case d.Rex == "":
		return Result{}, errors.New("rex not found on PATH")
	}
	wsName := j.name()
	ws := checkoutPath(d.Config.Dispatch.WorkspaceRoot, j.repo, wsName)
	// The marker must be writable before anything is made that it would record.
	if err := (note.Dispatch{Pane: "-", Workspace: ws}).Check(); err != nil {
		return Result{}, fmt.Errorf("dispatch.workspace_root: %w", err)
	}
	if fi, err := os.Stat(checkout); err != nil || !fi.IsDir() {
		return Result{}, fmt.Errorf("no checkout of %s at %s: clone it there, or set projects.%q.path", j.repo, checkout, j.repo)
	}
	// The prompt is read first: a private task that cannot be read leaves nothing behind.
	text, err := d.prompt(ctx, j, instruction)
	if err != nil {
		return Result{}, err
	}
	// A dispatch again starts its worker where the last one stopped: that one's tab goes before
	// anything is created, so two agents never write in one checkout, a refusal leaves nothing
	// behind, and its name is free again.
	if res.Closed, err = d.closePrevious(ctx, it); err != nil {
		return Result{}, err
	}
	// The marker is only one way to find that worker: an item carried over from an earlier day,
	// or whose marker was lost, has none. Rex knows the agent by the name this dispatch is about
	// to give.
	_, repo, _ := strings.Cut(j.repo, "/")
	named, err := d.closeNamed(ctx, it, repo, j.suffix(), ws)
	if err != nil {
		return Result{}, err
	}
	if named != "" {
		if res.Closed != "" {
			res.Closed += ", "
		}
		res.Closed += named
	}
	// The project's workspace, created when it has none, goes before the checkout is made.
	project, _, err := send.ProjectWorkspace(ctx, d.client(), d.Config.Projects, j.repo)
	if err != nil {
		return Result{}, err
	}
	// Naming the agent only reads, after the close that frees the name. Another agent may take
	// the name before this one starts: nothing here guards that race.
	taken, err := d.agentNames(ctx)
	if err != nil {
		return Result{}, err
	}
	agentName := send.AgentName(repo, j.suffix(), taken)
	if res.Reused, err = d.workspace(ctx, checkout, ws, wsName); err != nil {
		return Result{}, err
	}
	res.Workspace = ws

	prompt := text + "\n\n" + send.Closing(send.Item(it.ID), res.Path)
	pane, err := d.agent(ctx, harness, project.ID, ws, agentName, prompt)
	if err != nil {
		left := "workspace " + ws + " is left in place"
		if pane != "" {
			left += ", with its tab, pane " + pane
		}
		return Result{}, fmt.Errorf("%w; %s, and ^%s is not moved", err, left, it.ID)
	}
	res.To, res.Pane = project.Label, pane

	res.Note, err = d.Engine.Mutate(ctx, date, tool, func(n *note.Note, src []byte) ([]byte, string, error) {
		if n == nil {
			return nil, "", fmt.Errorf("no note %s", res.Path)
		}
		return record(n, src, it.ID, note.Dispatch{Pane: pane, Workspace: ws})
	})
	if err != nil {
		return Result{}, fmt.Errorf("the agent started in pane %s, workspace %s, but it is not recorded on ^%s: %w",
			pane, ws, it.ID, err)
	}
	return res, nil
}

// closePrevious closes the tab of the worker a fresh dispatch of it started before, under
// CloseTab's guards, and returns the tab it closed. A marker with no ws= records a session
// send's pane, never closed. It refuses while that worker is working or blocked, and while its
// tab stays for any other reason.
func (d Dispatcher) closePrevious(ctx context.Context, it *note.Item) (string, error) {
	prev := it.Dispatch
	if prev == nil || prev.Pane == "" || prev.Workspace == "" {
		return "", nil
	}
	c := d.client()
	tab, err := CloseTab(ctx, c, c.AgentList, prev.Pane, prev.Workspace)
	var kept *Kept
	switch {
	case errors.As(err, &kept) && kept.Running():
		return "", fmt.Errorf("^%s: its worker is still running: %s in pane %s is %s; dispatch it again once it is idle or done",
			it.ID, kept.Name, kept.Pane, kept.Status)
	case err != nil:
		return "", fmt.Errorf("^%s: not dispatched again: %w", it.ID, err)
	}
	return tab, nil
}

// closeNamed closes the tabs of the agents rex lists under a name a fresh dispatch of repo and
// suffix gives (send.IsAgentName), whatever their counter and whatever the item records, under
// CloseTab's guards in ws. It returns the tabs it closed, joined by ", ". It refuses while one
// is working or blocked, naming its pane, and while a tab stays for any other reason.
func (d Dispatcher) closeNamed(ctx context.Context, it *note.Item, repo, suffix, ws string) (string, error) {
	c := d.client()
	all, err := c.AgentList(ctx)
	if err != nil {
		return "", err
	}
	var closed []string
	for _, a := range all {
		// The name alone is not enough: another owner's repo of the same name has agents named
		// alike. The agent must also sit in ws or under it. One reporting no cwd cannot be placed,
		// so it does not match; the counter keeps its name apart.
		if a.Name == "" || a.Cwd == "" || !send.IsAgentName(a.Name, repo, suffix) ||
			!send.Within(resolvePath(ws), resolvePath(a.Cwd)) {
			continue
		}
		tab, err := CloseTab(ctx, c, c.AgentList, a.Pane, ws)
		var kept *Kept
		switch {
		case errors.As(err, &kept) && kept.Running():
			return "", fmt.Errorf("^%s: an agent of the name this dispatch uses is still running: %s in pane %s is %s; dispatch it again once it is idle or done",
				it.ID, kept.Name, kept.Pane, kept.Status)
		case err != nil:
			return "", fmt.Errorf("^%s: not dispatched again: %w", it.ID, err)
		case tab != "":
			closed = append(closed, tab)
		}
	}
	return strings.Join(closed, ", "), nil
}

// record writes d on work item id and moves it to IN_PROGRESS, unless it is there already.
func record(n *note.Note, src []byte, id string, d note.Dispatch) ([]byte, string, error) {
	out, err := note.SetDispatch(n, src, id, d)
	if err != nil {
		return nil, "", err
	}
	if n, err = note.Parse(out); err != nil {
		return nil, "", fmt.Errorf("the marker would leave a note that does not parse: %w", err)
	}
	if s, _ := note.StateOf(n.Item(id).Icon); s != note.InProgress {
		if out, err = note.TransitionItem(n, out, id, note.InProgress, summary); err != nil {
			return nil, "", err
		}
	}
	return out, "dispatch ^" + id + " to pane " + d.Pane, nil
}

// implement is the prompt that starts work on ref, with instruction after it.
func implement(ref note.Ref, instruction string) string {
	text := "/implement " + ref.URL()
	if instruction = strings.TrimSpace(instruction); instruction != "" {
		text += "\n\n" + instruction
	}
	return text
}

// instructionTail is instruction as a paragraph to append, or nothing when it is blank.
func instructionTail(instruction string) string {
	if instruction = strings.TrimSpace(instruction); instruction == "" {
		return ""
	}
	return "\n\n" + instruction
}

// publish is the paragraph that tells a fresh dispatch's worker to publish its work: push the
// bookmark named like the checkout (the head branch bosun's unblock and merge passes look a
// dispatch's PR up by), open the PR, and move the item to IN_REVIEW. The branch is j.name(),
// the same value that names the checkout. A Linear ref's PR body names the Linear issue, since
// `Fixes #N` would link nothing.
func (j job) publish(ref note.Ref) string {
	branch := j.name()
	closes := fmt.Sprintf("a line `Fixes #%d`", ref.N)
	if ref.Linear() {
		closes = "the Linear issue " + linearName(ref) + " (" + ref.URL() + ")"
	}
	return fmt.Sprintf("\n\nWhen the work is committed, publish it: create the bookmark `%[1]s` on its commit, push it with `jj git push -b %[1]s`, "+
		"open a pull request from `%[1]s` on the default branch whose body carries %[2]s, "+
		"then move the work item to IN_REVIEW with the pull request's link as its summary.", branch, closes)
}

// publishPrivate is publish for a private task (ADR 0017): the same steps, with no task text in
// the pull request.
func publishPrivate(branch string) string {
	return fmt.Sprintf("\n\nWhen the work is committed, publish it: create the bookmark `%[1]s` on its commit, push it with `jj git push -b %[1]s`, "+
		"open a pull request from `%[1]s` on the default branch, with none of the task in it, "+
		"then move the work item to IN_REVIEW with the pull request's link as its summary.", branch)
}

// privatePrompt is the prompt of a private task (ADR 0017): its title, description and
// comments, read through the beadwork tracker, and what the agent must keep out of the pull
// request, whose text others read while the task stays private.
func (d Dispatcher) privatePrompt(ctx context.Context, ref note.Ref, instruction string) (string, error) {
	if d.Beadwork == nil {
		return "", fmt.Errorf("%s: no private tracker is available: set projects.%q.private", ref, ref.Repo)
	}
	is, err := d.Beadwork.Issue(ctx, ref)
	if err != nil {
		return "", fmt.Errorf("%s: reading the task: %w", ref, err)
	}
	if is.State != tracker.Open {
		return "", fmt.Errorf("%s is closed: reopen it to dispatch it", ref)
	}
	name := tracker.TaskName(ref.Task)
	var b strings.Builder
	fmt.Fprintf(&b, "Implement the private task %s of %s, in this checkout, on its branch `%s`, which is named for you: do not rename it.\n\n", ref.Task, ref.Repo, name)
	fmt.Fprintf(&b, "Title: %s\n", is.Title)
	if desc := strings.TrimSpace(is.Body); desc != "" {
		fmt.Fprintf(&b, "\nDescription:\n%s\n", desc)
	}
	if len(is.Comments) > 0 {
		b.WriteString("\nComments, oldest first:\n")
		for _, c := range is.Comments {
			author := c.Author
			if author == "" {
				author = "(unknown)"
			}
			fmt.Fprintf(&b, "\n%s:\n%s\n", author, strings.TrimSpace(c.Text))
		}
	}
	b.WriteString("\nThe task is private, and the pull request is not. Write the pull request's title and body and every commit message from the diff, " +
		"as a reader who has never seen the task would need them. Never quote the task: not its title, its description, its comments, nor its id.")
	b.WriteString(publishPrivate(name))
	if instruction = strings.TrimSpace(instruction); instruction != "" {
		b.WriteString("\n\n" + instruction)
	}
	return b.String(), nil
}
