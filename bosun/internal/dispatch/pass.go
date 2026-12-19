// Package dispatch is bosun's dispatch pass (ADR 0015, steps 2 and 3): it first unblocks the
// `IN_REVIEW` items whose PRs need work (unblock.go), then picks the
// `ready-for-agent` issues of the projects that opted in, as work items in the day's *Agent
// queue*, and starts each in a `fresh` dispatch while the caps leave a slot. docs/bosun.md
// specifies it.
//
// Every note read and write goes through the worklog's CLI (package worklog); the issues come
// from the trackers. The package reads neither the environment nor the cwd.
package dispatch

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/firefly-engineering/quartermaster/bosun/internal/backoff"
	"github.com/firefly-engineering/quartermaster/bosun/internal/config"
	"github.com/firefly-engineering/quartermaster/bosun/internal/events"
	"github.com/firefly-engineering/quartermaster/bosun/internal/readystate"
	"github.com/firefly-engineering/quartermaster/bosun/internal/resolve"
	"github.com/firefly-engineering/quartermaster/bosun/internal/worklog"
	"github.com/firefly-engineering/quartermaster/internal/private"
	"github.com/firefly-engineering/quartermaster/internal/tracker"
	"github.com/firefly-engineering/quartermaster/skills"
)

// LabelNeedsInfo is the label the triage agent puts on a Linear issue it could not place, after
// commenting to ask which repo it belongs to.
const LabelNeedsInfo = "needs-info"

// Question is the summary of a `WAITING` item that asks the developer which repo an issue
// belongs to. The `question:` prefix is what `attention` lists it by (spec §6).
const Question = "question: which repo?"

// Notes is the worklog's CLI as the pass uses it; *worklog.Client is one.
type Notes interface {
	Day(ctx context.Context) (worklog.Day, error)
	UpsertItem(ctx context.Context, it worklog.NewItem) (worklog.Item, error)
	Record(ctx context.Context, by worklog.RecordBy) (worklog.Item, bool, error)
	Dispatch(ctx context.Context, id, mode string) error
	DispatchWith(ctx context.Context, id, mode, instruction string) error
	WritePart(ctx context.Context, p worklog.Part) error
	Transition(ctx context.Context, id, to, summary string) error
}

// Pass is one dispatch pass.
type Pass struct {
	Notes  Notes
	GitHub tracker.Tracker // the GitHub projects' issues; nil when gh is not available
	Linear tracker.Tracker // the Linear projects' issues; nil when there is none
	// Beadwork is the private trackers of the projects that have one (ADR 0017), synced around its
	// reads and writes; nil when none does. A project with a `private` table has its ready tasks
	// listed with its shared issues, in one queue.
	Beadwork tracker.Tracker
	// Git runs git with args and returns its standard output, for `git -C <checkout> config
	// user.name`, which `me` in a private tracker's assignee filter means (bw has no accounts); nil
	// when git is not available.
	Git private.Git
	// Backoff is the state that spaces out re-checking an unchanged PR (package backoff); nil
	// checks every one every pass.
	Backoff *backoff.Store
	Reviews Reviews   // the PRs' checks and comments, for the unblock step; nil leaves a project's items alone, with an error
	Agents  Agents    // rex's agents, to leave a running worker alone before calling GitHub; nil asks the worklog's guard alone
	Out     io.Writer // what the pass did, a line each
	// Events is where the pass reports what needs the developer: a project's failure, a hold, a
	// failed triage dispatch (package events). Nil keeps none.
	Events events.Sink
	// Rituals is the worklog's report of the rituals (ADR 0019), read at the start of the tick: a
	// due ritual holds back what its scope covers (gate.go). RitualsErr is the failure of reading
	// it, which holds back everything.
	Rituals    worklog.Rituals
	RitualsErr error
	// Quota paces each account's agent quota (ADR 0020): a pick or unblock whose tier routes to a
	// harness of an account ahead of pace is held back. Nil paces none.
	Quota Quota
	// Ready keeps the ready issues of each GitHub project between passes, so a pass asks GitHub
	// for the changes since the last one (package readystate). Nil lists in full every pass. The
	// caller saves it after Run.
	Ready *readystate.Store
}

// Run runs the pass over the projects of cfg that have a dispatch table. A failure on one
// project or issue is reported in the error, joined with the others, and the pass goes on.
func (p Pass) Run(ctx context.Context, cfg config.Config) error {
	var repos []string
	for repo, pr := range cfg.Projects {
		if pr.Dispatch != nil {
			repos = append(repos, repo)
		}
	}
	if len(repos) == 0 {
		return nil
	}
	slices.Sort(repos)
	if p.RitualsErr != nil {
		return fmt.Errorf("dispatch: the rituals could not be checked, so nothing is dispatched this tick: %w", p.RitualsErr)
	}

	day, err := p.Notes.Day(ctx)
	if errors.Is(err, worklog.ErrNoNote) {
		return nil // nothing opened today: a quiet tick says nothing
	}
	if err != nil {
		return fmt.Errorf("dispatch: %w", err)
	}
	if p.Events == nil {
		p.Events = events.Discard
	}
	r := &run{Pass: p, cfg: cfg, day: day, byRef: map[string][]worklog.Item{}, byID: map[string]worklog.Item{},
		live: map[string]int{}, owners: map[string]*ownerList{}, failed: map[string]error{}, unlisted: map[string]bool{}, triaged: map[string]triageState{},
		gate: newGate(p.Rituals)}
	if r.gate.global != nil {
		return r.say(r.gate.sayGlobal())
	}
	r.paceQuota(ctx)
	for _, it := range day.Items {
		r.byID[it.ID] = it
		if it.Ref != "" {
			r.byRef[it.Ref] = append(r.byRef[it.Ref], it)
		}
		if it.Ws != "" && it.State == "IN_PROGRESS" { // the agents running now
			r.live[it.Repo]++
			r.liveAll++
		}
	}

	// The slots are shared: unblocking (ADR 0015 step 2) goes first and hands what it leaves to
	// the picks (step 3). A threshold on the items waiting in review (step 4) stops the picks
	// only, and goes in front of pick.
	left := slots{global: cfg.Dispatch.Max - r.liveAll, project: map[string]int{}}
	for _, repo := range repos {
		left.project[repo] = cfg.Projects[repo].Dispatch.Max - r.live[repo]
	}
	r.announceHeld(repos)
	left = r.unblock(ctx, repos, left)
	held := r.holdPicks(repos)
	if !held {
		r.pick(ctx, r.unheld(repos), left)
	}
	r.settle(repos, !held)
	return errors.Join(r.errs...)
}

// humanGated counts the `IN_REVIEW` items waiting on the developer: those of the projects with a
// dispatch table and no `auto_merge` policy (a policy covers the others), with or without a
// `ws=` marker, in whatever section.
func (r *run) humanGated(repos []string) int {
	n := 0
	for _, it := range r.day.Items {
		if it.State == "IN_REVIEW" && slices.Contains(repos, it.Repo) && r.cfg.Projects[it.Repo].AutoMerge == nil {
			n++
		}
	}
	return n
}

// humanGatedIn is the part of humanGated that sits in project repo's section.
func (r *run) humanGatedIn(repo string) int {
	n := 0
	for _, it := range r.day.Items {
		if it.State == "IN_REVIEW" && it.Repo == repo && r.cfg.Projects[repo].AutoMerge == nil {
			n++
		}
	}
	return n
}

// clearHold reports that no project's picks are held back.
func (r *run) clearHold(repos []string) {
	for _, repo := range repos {
		r.Events.Clear(events.Hold, repo)
	}
}

// holdPicks is step 4: with `max_in_review` set and that many human-gated items in review, the
// picks are held back, and the pass says so.
func (r *run) holdPicks(repos []string) bool {
	if r.cfg.Dispatch == nil || r.cfg.Dispatch.MaxInReview == nil {
		r.clearHold(repos)
		return false
	}
	limit, n := *r.cfg.Dispatch.MaxInReview, r.humanGated(repos)
	if n < limit {
		r.clearHold(repos)
		return false
	}
	// The hold is the developer's to lift in the projects whose reviews wait on them: one event
	// for each of those, and none for a project that holds no review.
	for _, repo := range repos {
		if waiting := r.humanGatedIn(repo); waiting > 0 {
			r.Events.Raise(events.Held(repo, waiting, n, limit))
		} else {
			r.Events.Clear(events.Hold, repo)
		}
	}
	if err := r.say(fmt.Sprintf("dispatch: held back new picks: %d IN_REVIEW item(s) wait on you, max_in_review is %d", n, limit)); err != nil {
		r.report(err)
	}
	return true
}

// pick is step 3: it lists the issues of the opted-in projects and starts the first of them that
// the slots left admit.
func (r *run) pick(ctx context.Context, repos []string, left slots) {
	var cs []candidate
	for _, repo := range repos {
		pr := r.cfg.Projects[repo]
		if pr.Linear == nil && (pr.Dispatch.Max <= r.live[repo] || r.cfg.Dispatch.Max <= r.liveAll) {
			continue // at a cap, with no `question:` to write: no need to list its issues
		}
		cs = append(cs, r.candidates(ctx, repo)...)
	}
	rank(cs)
	for _, c := range cs {
		if c.kind == triage {
			r.triaged[c.repo] = triagePending // until it runs: a cap may leave it to the next pass
		}
	}
	for _, c := range choose(cs, left) {
		err := c.run(ctx)
		switch {
		case err == nil && c.kind == triage:
			r.triaged[c.repo] = triageStarted
		case err != nil && c.kind == triage:
			r.triaged[c.repo] = triageFailed
			r.Events.Raise(events.TriageFailed(c.repo, c.issue.Ref.String(), err))
			r.errs = append(r.errs, err)
		case err != nil:
			r.fail(c.repo, err)
		}
	}
}

// triageState is what a pass learned of a project's triage dispatch.
type triageState int

const (
	triageNone    triageState = iota // no triage was due, as far as the pass could see
	triagePending                    // one was due and a cap left it for the next pass
	triageStarted                    // one was dispatched
	triageFailed                     // one failed
)

// settle reports to the events what the pass found for each project: an error event for a
// project with a failure, none for one without; a triage event for a failed triage dispatch,
// none for a project whose triage ran or was never due. A triage the caps left for the next pass,
// and a project whose issues could not be listed, leave the event as it is: the pass did not look,
// as it did not when it held the picks back (picked is false).
func (r *run) settle(repos []string, picked bool) {
	for _, repo := range repos {
		if err := r.failed[repo]; err != nil {
			r.Events.Raise(events.PassFailed("dispatch", repo, err))
		} else {
			r.Events.Clear(events.Error, repo)
		}
		if st := r.triaged[repo]; picked && st != triageFailed && st != triagePending && !r.unlisted[repo] {
			r.Events.Clear(events.Triage, repo)
		}
	}
}

// say writes a line of the pass's report.
func (p Pass) say(line string) error {
	if p.Out == nil {
		return nil
	}
	_, err := fmt.Fprintln(p.Out, line)
	return err
}

// run is the state of one pass.
type run struct {
	Pass
	cfg     config.Config
	day     worklog.Day
	byRef   map[string][]worklog.Item // the open records by ref
	byID    map[string]worklog.Item
	live    map[string]int // running fresh dispatches (IN_PROGRESS) by project
	gate    gate           // what the due rituals hold back
	liveAll int
	owners  map[string]*ownerList // each wildcard owner's one search of the pass
	errs    []error
	failed  map[string]error       // the first failure of each project, which the error event names
	triaged map[string]triageState // what the pass found of each project's triage dispatch
	// unlisted holds the projects whose issues the pass could not list: it cannot tell their
	// triage is clear.
	unlisted map[string]bool
	// statuses are rex's agents' statuses by pane, read once when the unblock step first needs them.
	statuses map[string]string
	// quotaHold is why each harness of an account ahead of pace is held, by harness's name, and
	// quotaTold the harnesses whose hold the report has said (quota.go).
	quotaHold map[string]string
	quotaTold map[string]bool
}

func (r *run) report(err error) { r.errs = append(r.errs, err) }

// fail is report for a failure of project repo's pass.
func (r *run) fail(repo string, err error) {
	r.report(err)
	if r.failed[repo] == nil {
		r.failed[repo] = err
	}
}

// issues lists the new work of project repo: its Linear team's issues when it has one, else
// its own repo's.
func (r *run) issues(ctx context.Context, repo string) ([]tracker.Issue, error) {
	pr := r.cfg.Projects[repo]
	filter := r.cfg.ProjectFilter(repo)
	if pr.Linear != nil {
		if r.Linear == nil {
			return nil, errors.New("linear is not available")
		}
		return r.Linear.Ready(ctx, pr.Linear.Team, filter)
	}
	if r.GitHub == nil {
		return nil, errors.New("gh is not available")
	}
	if owner := r.cfg.FromWildcard[repo]; owner != "" {
		if _, ok := r.GitHub.(tracker.OwnerReader); ok {
			return r.ownerReady(ctx, owner, repo, filter)
		}
	}
	if r.Ready == nil {
		return r.GitHub.Ready(ctx, repo, filter)
	}
	// The listing's key is the project. The signature is the filter, so a changed filter lists in full.
	return r.Ready.List(repo, filterSig(filter), func(since time.Time) ([]tracker.Issue, error) {
		f := filter
		f.Since = since
		return r.GitHub.Ready(ctx, repo, f)
	})
}

// ownerList is one owner's ready issues, split by repo (lowercased), or why they could not be listed.
type ownerList struct {
	byRepo map[string][]tracker.Issue
	err    error
}

// filterSig names the filter of a listing in readystate: a listing kept under another is full.
func filterSig(f tracker.Filter) string { return fmt.Sprintf("%q %q", f.Assignees, f.GitHub) }

// ownerReady is the ready issues of repo, a project that came from owner's wildcard. The first
// such repo asked for makes the pass's one search of the owner's issues (all projects of a
// wildcard share its filter), and the others are answered from it: the search lists every repo of
// the owner, and only those the wildcard opted in, which a repo with no checkout is not, are kept.
func (r *run) ownerReady(ctx context.Context, owner, repo string, filter tracker.Filter) ([]tracker.Issue, error) {
	l, ok := r.owners[owner]
	if !ok {
		l = &ownerList{byRepo: map[string][]tracker.Issue{}}
		r.owners[owner] = l
		reader := r.GitHub.(tracker.OwnerReader)
		list := func(since time.Time) ([]tracker.Issue, error) {
			return reader.ReadyInOwner(ctx, tracker.OwnerReadyQuery{Owner: owner, Filter: filter, Since: since})
		}
		var all []tracker.Issue
		var err error
		if r.Ready == nil {
			all, err = list(time.Time{})
		} else {
			// One listing for the owner, under its wildcard's name, as a project's is under its own.
			all, err = r.Ready.List(owner+"/*", filterSig(filter), list)
		}
		l.err = err
		for _, is := range all {
			key := strings.ToLower(is.Ref.Repo)
			l.byRepo[key] = append(l.byRepo[key], is)
		}
	}
	if l.err != nil {
		return nil, l.err
	}
	issues := slices.Clone(l.byRepo[strings.ToLower(repo)])
	for i := range issues {
		issues[i].Ref.Repo = repo // the project's own spelling, which its items' refs use
	}
	return issues, nil
}

// privateIssues lists the ready tasks of project repo's private tracker (ADR 0017), or none when
// it has no private tracker. The filter is the project's own, with `me` resolved: bw has no
// accounts, so `me` is the `git config user.name` of the project's checkout.
func (r *run) privateIssues(ctx context.Context, repo string) ([]tracker.Issue, error) {
	pr := r.cfg.Projects[repo]
	if pr.Private == nil {
		return nil, nil
	}
	if r.Beadwork == nil {
		return nil, errors.New("beadwork is not available")
	}
	filter := r.cfg.ProjectFilter(repo)
	if slices.Contains(filter.Assignees, tracker.Me) {
		name, err := r.userName(ctx, r.cfg.Checkout(repo))
		if err != nil {
			return nil, fmt.Errorf("private tracker: assignee %q: %w", tracker.Me, err)
		}
		filter.Assignees = slices.Clone(filter.Assignees)
		for i, a := range filter.Assignees {
			if a == tracker.Me {
				filter.Assignees[i] = name
			}
		}
	}
	return r.Beadwork.Ready(ctx, repo, filter)
}

// userName is `git config user.name` in the checkout dir.
func (r *run) userName(ctx context.Context, dir string) (string, error) {
	if r.Git == nil {
		return "", errors.New("git is not available to read user.name")
	}
	out, err := r.Git(ctx, "-C", dir, "config", "user.name")
	if err != nil {
		return "", fmt.Errorf("reading git config user.name in %s: %w", dir, err)
	}
	name := strings.TrimSpace(string(out))
	if name == "" {
		return "", fmt.Errorf("git config user.name is empty in %s", dir)
	}
	return name, nil
}

// candidates are the issues of project repo the pass may dispatch: its shared tracker's, and its
// private tracker's tasks when it has one, in one list. A Linear issue belongs to repo when the
// resolver says so, and when it resolves to none, to a triage when repo is the first of the
// candidates that opted in, so one project's pass handles it. A failure of one tracker is
// reported and leaves the other's work in.
func (r *run) candidates(ctx context.Context, repo string) []candidate {
	var cs []candidate
	issues, err := r.issues(ctx, repo)
	if err != nil {
		r.fail(repo, fmt.Errorf("dispatch: %s: %w", repo, err))
		r.unlisted[repo] = true
	}
	for _, is := range issues {
		if slices.Contains(is.Labels, tracker.LabelHuman) {
			continue // the supervised mode: never picked
		}
		if r.waits(ctx, repo, is) {
			continue
		}
		if is.Ref.Linear() {
			if c, ok := r.linear(ctx, repo, is); ok {
				cs = append(cs, c)
			}
			continue
		}
		if c, ok := r.implement(ctx, repo, is); ok {
			cs = append(cs, c)
		}
	}
	tasks, err := r.privateIssues(ctx, repo)
	if err != nil {
		r.fail(repo, fmt.Errorf("dispatch: %s: %w", repo, err))
		r.unlisted[repo] = true
	}
	for _, is := range tasks {
		if slices.Contains(is.Labels, tracker.LabelHuman) {
			continue
		}
		if c, ok := r.implement(ctx, repo, is); ok {
			cs = append(cs, c)
		}
	}
	return cs
}

// waits reports whether issue is has an open blocker, which holds it back: it is not picked, and
// no item is made for it. A blocker the listing saw as open is read again (a GitHub one through
// the ETag cache, which a 304 makes free), as it may have closed without the issue changing, so
// that the issue is picked on the first pass after its last blocker closes. A blocker that cannot
// be read holds the issue and fails the project's pass. The first pass to hold an issue says so.
func (r *run) waits(ctx context.Context, repo string, is tracker.Issue) bool {
	ref := is.Ref.String()
	var on tracker.Ref
	for _, b := range is.BlockedBy {
		if b.State != tracker.Open {
			continue
		}
		if !b.Ref.Linear() && r.GitHub != nil {
			cur, err := r.GitHub.Issue(ctx, b.Ref)
			if err != nil {
				r.fail(repo, fmt.Errorf("dispatch: %s: blocker %s: %w", ref, b.Ref, err))
				return true
			}
			if cur.State != tracker.Open {
				continue
			}
		}
		on = b.Ref
		break
	}
	if on == (tracker.Ref{}) {
		if r.Ready != nil {
			r.Ready.Release(ref)
		}
		return false
	}
	if r.Ready == nil || r.Ready.Announce(ref) {
		if err := r.say(fmt.Sprintf("dispatch: %s waits on %s", ref, on)); err != nil {
			r.report(err)
		}
	}
	return true
}

// linear is the candidate for a Linear issue listed under project repo, if it is repo's.
func (r *run) linear(ctx context.Context, repo string, is tracker.Issue) (candidate, bool) {
	// The note section holding the issue's work item is the resolver's first step.
	var section string
	if items := r.byRef[is.Ref.String()]; len(items) == 1 {
		section = items[0].Repo
	}
	res := resolve.Resolve(resolve.Issue{Issue: is, LinearProject: is.Project}, section, r.cfg)
	if res.Resolved() {
		r.closeAnswered(ctx, is, res.Repo)
		if res.Repo != repo {
			return candidate{}, false
		}
		return r.implement(ctx, repo, is)
	}
	var enabled []string
	for _, c := range res.Candidates {
		if r.cfg.Projects[c].Dispatch != nil {
			enabled = append(enabled, c)
		}
	}
	if len(enabled) == 0 || enabled[0] != repo {
		return candidate{}, false
	}
	return r.triage(ctx, enabled, is)
}

// implement is the candidate that starts the work of issue is, in project repo: a new work item
// and its fresh dispatch, or the fresh dispatch of the `TODO` item an earlier pass left. Any
// other work item for the issue, or a live dispatch, leaves it alone.
func (r *run) implement(ctx context.Context, repo string, is tracker.Issue) (candidate, bool) {
	pr := r.cfg.Projects[repo]
	ref := is.Ref.String()
	// The project's own tier held the whole project back already (announceHeld); the tier the
	// issue's label gives may route to a harness a due ritual holds back, which only this issue is.
	tier, _, _, _ := tierOf(is, pr.Dispatch.Tier)
	if why, held := r.quotaHolds(tier); held {
		if err := r.say(fmt.Sprintf("dispatch: %s: held back: %s", ref, why)); err != nil {
			r.report(err)
		}
		return candidate{}, false
	}
	if tier != pr.Dispatch.Tier {
		if rit, held := r.gate.holds(repo, tier); held {
			if err := r.say(fmt.Sprintf("dispatch: %s: held back: %s", ref, describe(rit))); err != nil {
				r.report(err)
			}
			return candidate{}, false
		}
	}
	c := candidate{kind: implement, repo: repo, issue: is, weight: pr.Dispatch.Weight}
	for _, o := range r.day.Objectives {
		if !worklog.Terminal(o.State) && mentions(o.Text, is) {
			c.objective = true
		}
	}
	// The claim check (ADR 0021): the record of the issue's ref, whatever the day it was made.
	// Only a TODO record, the backlog, or none at all is new work.
	var id string
	switch items := r.byRef[ref]; {
	case len(items) == 0:
		// day_read lists the open records only: a closed one for the ref, DONE or DROPPED, is
		// the issue's work finished or given up, and a ready label left on it does not reopen it.
		closed, err := r.recordOf(ctx, worklog.RecordBy{Ref: ref})
		switch {
		case err != nil:
			r.fail(repo, fmt.Errorf("dispatch: %s: %w", ref, err))
			return candidate{}, false
		case closed != nil:
			r.skipClaimed(ref, *closed)
			return candidate{}, false
		}
	case len(items) == 1 && items[0].State == "TODO" && !items[0].Marked() && items[0].Kind == worklog.KindIssue:
		id = items[0].ID // the backlog's: a record made by a pick whose dispatch failed, or by hand
	case len(items) == 1 && items[0].State == "TODO" && !items[0].Marked():
		// A TODO record of another kind, a triage or a decision, is not work bosun starts.
		if err := r.say(fmt.Sprintf("dispatch: %s: skipped: ^%s is a TODO %s record, not an issue, so it is not bosun's to start",
			ref, items[0].ID, items[0].Kind)); err != nil {
			r.report(err)
		}
		return candidate{}, false
	default:
		r.skipClaimed(ref, items[0]) // a record past TODO, or a dispatch, is no new work
		return candidate{}, false
	}
	c.run = func(ctx context.Context) error {
		if id == "" {
			it, err := r.Notes.UpsertItem(ctx, worklog.NewItem{
				Repo: repo, Kind: worklog.KindIssue, Title: title(is.Title, ref), Ref: ref, Tier: r.tier(is, pr.Dispatch.Tier),
			})
			if err != nil {
				return fmt.Errorf("dispatch: %s: %w", ref, err)
			}
			if it.Claimed() { // claimed between the read and the write
				r.skipClaimed(ref, it)
				return nil
			}
			id = it.ID
		}
		if err := r.Notes.Dispatch(ctx, id, worklog.Fresh); err != nil {
			if errors.Is(err, worklog.ErrClaimed) {
				// Someone claimed it since the read: the work is theirs, which is no failure.
				return r.say(fmt.Sprintf("dispatch: %s: skipped: ^%s was claimed meanwhile", ref, id))
			}
			return fmt.Errorf("dispatch: %s: ^%s stays TODO: %w", ref, id, err)
		}
		return r.say(fmt.Sprintf("dispatch: %s: dispatched ^%s in %s", ref, id, repo))
	}
	return c, true
}

// recordOf reads the record by, whatever its state: nil when there is none, or when it is TODO
// (a backlog record is no claim, and an open one is in the day already).
func (r *run) recordOf(ctx context.Context, by worklog.RecordBy) (*worklog.Item, error) {
	it, ok, err := r.Notes.Record(ctx, by)
	if err != nil || !ok || !it.Claimed() {
		return nil, err
	}
	return &it, nil
}

// skipClaimed says that the issue ref is left alone because its record is claimed or finished.
func (r *run) skipClaimed(ref string, it worklog.Item) {
	if err := r.say(fmt.Sprintf("dispatch: %s: skipped: ^%s is %s", ref, it.ID, it.State)); err != nil {
		r.report(err)
	}
}

// tier is the tier of the work item made for issue is (ADR 0020), as tierOf says, with a label
// that names no tier said once: the item is made right after, and a tier an item already has is
// never changed, as tier is asked only for an item about to be made.
func (r *run) tier(is tracker.Issue, fallback string) string {
	tier, unknown, bad, err := tierOf(is, fallback)
	switch {
	case err != nil:
		r.report(fmt.Errorf("dispatch: %s: tier label: %w", is.Ref, err))
	case bad:
		if err := r.say(fmt.Sprintf("dispatch: %s: label %s%s names no tier: no tier set", is.Ref, TierLabelPrefix, unknown)); err != nil {
			r.report(err)
		}
	}
	return tier
}

// tierOf is the tier the `tier:<name>` label of issue is gives its item. No label, and a label
// naming no tier of the worklog skill's table, leave fallback, the project's own tier, "" for
// none, so the worklog routes the item through [tiers] default; unknown is the name such a label
// gave, and bad that there was one.
func tierOf(is tracker.Issue, fallback string) (tier, unknown string, bad bool, err error) {
	name, ok := TierLabel(is.Labels)
	if !ok {
		return fallback, "", false, nil
	}
	tiers, err := skills.Tiers()
	if err != nil {
		return fallback, "", false, err
	}
	if !slices.Contains(tiers, name) {
		return fallback, name, true, nil
	}
	return name, "", false, nil
}

// TierLabelPrefix starts the label that gives an issue's tier: `tier:<name>`.
const TierLabelPrefix = "tier:"

// TierLabel is the name in the first `tier:<name>` label among labels, and whether there is one.
// The prefix and the name are compared lowercased.
func TierLabel(labels []string) (name string, ok bool) {
	for _, l := range labels {
		l = strings.ToLower(strings.TrimSpace(l))
		if n, found := strings.CutPrefix(l, TierLabelPrefix); found {
			return strings.TrimSpace(n), true
		}
	}
	return "", false
}

// triage decides what an issue no `repo:` label places needs, among the repos enabled that it
// could belong to. The item that tracks it is `which-repo-<name>`, with no ref, so its section is
// never taken for the issue's repo:
//
//   - no item and no `needs-info` label: a triage agent, by a session dispatch of the item's
//     prompt to the first of the repos;
//   - the label: the item moved to `WAITING` with [Question], or created there, now, whatever
//     the caps;
//   - an item with no dispatch, and no label: the dispatch again;
//   - otherwise the agent is working, or the developer has been asked: nothing.
func (r *run) triage(ctx context.Context, enabled []string, is tracker.Issue) (candidate, bool) {
	repo := enabled[0]
	pr := r.cfg.Projects[repo]
	ref := is.Ref.String()
	id := "which-repo-" + itemID(is.Ref)
	t, have := r.byID[id]
	if !have {
		// A closed triage record is not listed: the question is settled, or the developer dropped it.
		if closed, err := r.recordOf(ctx, worklog.RecordBy{ID: id}); err != nil {
			r.fail(repo, fmt.Errorf("dispatch: %s: %w", is.Ref, err))
			return candidate{}, false
		} else if closed != nil {
			return candidate{}, false
		}
	}
	needsInfo := slices.Contains(is.Labels, LabelNeedsInfo)
	ident := is.Ref.Team + "-" + strconv.Itoa(is.Ref.N)
	switch {
	case have && (worklog.Terminal(t.State) || t.State == "WAITING"):
		return candidate{}, false
	case needsInfo:
		r.ask(ctx, repo, id, ident, is, have)
		return candidate{}, false
	case have && t.Marked():
		return candidate{}, false // its agent is working
	}
	if _, held := r.quotaHolds(pr.Dispatch.Tier); held {
		return candidate{}, false // the triage agent draws on the account that is ahead of pace
	}
	c := candidate{kind: triage, repo: repo, issue: is, weight: pr.Dispatch.Weight}
	c.run = func(ctx context.Context) error {
		if !have {
			_, err := r.Notes.UpsertItem(ctx, worklog.NewItem{
				ID: id, Repo: repo, Kind: worklog.KindIssue, Title: "Triage " + ident + ": which repo?",
				Tier:   pr.Dispatch.Tier,
				Prompt: &worklog.Prompt{To: repo, Text: triagePrompt(is, enabled)},
			})
			if err != nil {
				return fmt.Errorf("dispatch: %s: triage: %w", ref, err)
			}
		}
		if err := r.Notes.Dispatch(ctx, id, worklog.Session); err != nil {
			if errors.Is(err, worklog.ErrClaimed) {
				return r.say(fmt.Sprintf("dispatch: %s: skipped: triage ^%s was claimed meanwhile", ref, id))
			}
			return fmt.Errorf("dispatch: %s: triage ^%s stays TODO: %w", ref, id, err)
		}
		return r.say(fmt.Sprintf("dispatch: %s: no repo; dispatched a triage agent ^%s via %s", ref, id, repo))
	}
	return c, true
}

// ask moves the triage item id to `WAITING` with [Question] (creating it first when the note has
// none), so the developer is asked which repo the issue belongs to.
func (r *run) ask(ctx context.Context, repo, id, ident string, is tracker.Issue, have bool) {
	ref := is.Ref.String()
	if !have {
		it := worklog.NewItem{ID: id, Repo: repo, Kind: worklog.KindIssue,
			Title: ident + ": " + title(is.Title, ident) + " (" + is.URL + ")"}
		if _, err := r.Notes.UpsertItem(ctx, it); err != nil {
			r.fail(repo, fmt.Errorf("dispatch: %s: %w", ref, err))
			return
		}
	}
	if err := r.Notes.Transition(ctx, id, "WAITING", Question); err != nil {
		r.fail(repo, fmt.Errorf("dispatch: %s: ^%s stays as it was: %w", ref, id, err))
		return
	}
	r.byID[id] = worklog.Item{Repo: repo, ID: id, State: "WAITING"}
	if err := r.say(fmt.Sprintf("dispatch: %s: no repo, and the triage could not decide; ^%s asks which", ref, id)); err != nil {
		r.report(err)
	}
}

// closeAnswered closes the `WAITING` triage item of an issue that now has a repo: the question
// is answered.
func (r *run) closeAnswered(ctx context.Context, is tracker.Issue, repo string) {
	id := "which-repo-" + itemID(is.Ref)
	if t, ok := r.byID[id]; !ok || t.State != "WAITING" {
		return
	}
	if err := r.Notes.Transition(ctx, id, "DONE", "answered: "+is.Ref.String()+" belongs to "+repo); err != nil {
		r.report(fmt.Errorf("dispatch: %s: ^%s stays WAITING: %w", is.Ref, id, err))
		return
	}
	t := r.byID[id]
	t.State = "DONE"
	r.byID[id] = t
}

// triagePrompt is what the triage agent is sent: the issue, the candidate repos, and the two
// ways out.
func triagePrompt(is tracker.Issue, repos []string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Triage the Linear issue %s: %s\n%s\n\n", is.Ref.Team+"-"+strconv.Itoa(is.Ref.N), is.Title, is.URL)
	b.WriteString("It is ready for an agent, but belongs to one of these repos, and nothing says which:\n\n")
	for _, repo := range repos {
		fmt.Fprintf(&b, "- %s\n", repo)
	}
	b.WriteString("\nRead the issue and decide. If one repo clearly fits, add the label `repo:<repo>` to the issue " +
		"(the repo's name alone, or `repo:<owner>/<repo>` when two of them share a name). " +
		"If you cannot decide, comment on the issue asking which repo it belongs to, and add the label `" + LabelNeedsInfo + "`. " +
		"Do nothing else: do not implement it, and do not change its other labels.")
	return b.String()
}

// itemID is the id of the work item for ref (tracker.ItemID).
func itemID(ref tracker.Ref) string { return tracker.ItemID(ref) }

// title is an item title from an issue's: one line, without the ` — ` that separates a title
// from the rest of the item's line. fallback stands in for an empty one.
func title(t, fallback string) string {
	t = strings.TrimSpace(strings.Join(strings.Fields(t), " "))
	t = strings.ReplaceAll(t, " — ", " - ")
	if t == "" {
		return fallback
	}
	return t
}
