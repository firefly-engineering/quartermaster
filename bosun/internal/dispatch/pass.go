// Package dispatch is bosun's dispatch pass (ADR 0015, steps 2-4): it first unblocks `IN_REVIEW`
// items whose PR has a red check, new review comments or a conflict with its base (unblock.go),
// then picks the `ready-for-agent` issues of the projects that opted in, ranks them, holds the
// caps, waits on an environment, or on the machines, the worklog says are full, or on a project's
// template it says is missing (one line a tick, and for the template an event; ADR 0032, ADR 0033),
// upserts each as a work item in the day's *Agent queue*, and starts it in a `fresh` dispatch—related
// issues as one batch (group.go, pure, and batch.go; ADR 0023). It also triages a Linear issue with
// no repo and the GitHub triage candidates of projects with `triage = true` (candidates.go, ADR 0027),
// and holds runs for a harness whose preflight fails, but for what only a reviewer would lack
// (preflight.go, docs/bosun.md, "Preflight"). docs/bosun.md specifies it.
//
// Every note read and write goes through the worklog's CLI (package worklog); the issues come
// from the trackers. The package reads neither the environment nor the cwd.
package dispatch

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/firefly-engineering/quartermaster/bosun/internal/backoff"
	"github.com/firefly-engineering/quartermaster/bosun/internal/breaker"
	"github.com/firefly-engineering/quartermaster/bosun/internal/config"
	"github.com/firefly-engineering/quartermaster/bosun/internal/events"
	"github.com/firefly-engineering/quartermaster/bosun/internal/readystate"
	"github.com/firefly-engineering/quartermaster/bosun/internal/resolve"
	"github.com/firefly-engineering/quartermaster/bosun/internal/stale"
	"github.com/firefly-engineering/quartermaster/bosun/internal/worklog"
	"github.com/firefly-engineering/quartermaster/internal/private"
	"github.com/firefly-engineering/quartermaster/internal/quota"
	"github.com/firefly-engineering/quartermaster/internal/tracker"
	"github.com/firefly-engineering/quartermaster/internal/vocab"
	"github.com/firefly-engineering/quartermaster/skills"
)

// LabelNeedsInfo is the label the triage agent puts on a Linear issue it could not place, after
// commenting to ask which repo it belongs to.
const LabelNeedsInfo = "needs-info"

// Question is the summary of a `WAITING` item that asks the developer which repo an issue
// belongs to. The `question:` prefix is what `attention` lists it by (spec §6).
const Question = vocab.QuestionPrefix + " which repo?"

// Notes is the worklog's CLI as the pass uses it; *worklog.Client is one.
type Notes interface {
	// OpenWorkspace opens the rex workspace of project repo when it has none, and reports whether
	// it did.
	OpenWorkspace(ctx context.Context, repo string) (opened bool, err error)
	Day(ctx context.Context) (worklog.Day, error)
	UpsertItem(ctx context.Context, it worklog.NewItem) (worklog.Item, error)
	UpsertBatch(ctx context.Context, b worklog.NewBatch) (worklog.Item, error)
	Record(ctx context.Context, by worklog.RecordBy) (worklog.Item, bool, error)
	Dispatch(ctx context.Context, id, mode string) error
	DispatchWith(ctx context.Context, id, mode, instruction string) error
	WritePart(ctx context.Context, p worklog.Part) error
	Transition(ctx context.Context, id, to, summary string) (worklog.Item, error)
}

// Pass is one dispatch pass.
type Pass struct {
	Notes  Notes
	GitHub tracker.Tracker // the GitHub projects' issues; nil when gh is not available
	Linear tracker.Tracker // the Linear projects' issues; nil when there is none
	Jira   tracker.Tracker // the Jira projects' tickets; nil when there is none
	// Beadwork is the private trackers of the projects that have one (ADR 0017), synced around its
	// reads and writes; nil when none does. A project with a `private` table has its ready tasks
	// listed with its shared issues, in one queue.
	Beadwork tracker.Tracker
	// Git runs git with args and returns its standard output, for `git -C <checkout> config
	// user.name`, which `me` in a private tracker's assignee filter means (bw has no accounts); nil
	// when git is not available.
	Git private.Git
	// Backoff is the state that spaces out re-checking an unchanged PR and retrying a failed
	// triage or implement pick (package backoff); nil never backs off.
	Backoff *backoff.Store
	// Stale keeps since when each ready issue has been skipped for the same unexpected reason
	// (package stale); nil raises no event for one.
	Stale *stale.Store
	// Breaker stops the triage of a project whose triage agents keep stalling (package breaker);
	// nil stops none.
	Breaker *breaker.Store
	// Off is the projects with a dispatch table that the developer switched off, which cfg no
	// longer holds: their issues are skipped as expected, so what is kept of them and their stale
	// events go. Their template events are the tick's to close, through events.Recorder.Settle.
	Off []string
	// Held is the projects the pass leaves alone, as their GitHub identity's rate-limit budget is low:
	// nothing of them is listed, triaged, unblocked or picked, and their events stay as they are. Their
	// running agents and their reviews count against the global caps all the same. An issue that may
	// belong to one of them, the first of its candidates, waits with it.
	Held    map[string]bool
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
	// Profile is what the developer chose to have worked on: the projects of a profile rank before the
	// others, and off starts nothing new. The zero value is none.
	Profile worklog.Profile
	// Quota paces each quota (ADR 0020, ADR 0024): a pick, batch or unblock is held back when no
	// channel that may run its tier has headroom. Nil paces none.
	Quota Quota
	// Preflight is the harnesses whose sandboxed launch lacks something this tick, by
	// worklog.PreflightKey, each with what it lacks: runs (picks, batches and unblocks) that would
	// resolve to one are held back (preflight.go); triages work in a session and are not held.
	Preflight map[string][]string
	// Ready keeps the ready issues of each GitHub project between passes, so a pass asks GitHub
	// for the changes since the last one (package readystate). Nil lists in full every pass. The
	// caller saves it after Run.
	Ready *readystate.Store
	// Changed, when set, is told of what the pass saw or did that keeps bosun active
	// (docs/bosun.md, "Pace"): an issue newly ready, a dispatch, an unblock.
	Changed func()
}

// changed tells Changed.
func (p Pass) changed() {
	if p.Changed != nil {
		p.Changed()
	}
}

// noteReady keeps what the listing key found ready, and reports a new one to Changed.
func (r *run) noteReady(key string, issues []tracker.Issue) {
	if r.Ready == nil {
		return
	}
	refs := make([]string, len(issues))
	for i, is := range issues {
		refs[i] = is.Ref.String()
	}
	if r.Ready.New(key, refs) {
		r.changed()
	}
}

// raisePickFailures re-raises the error event for each project in repos that has an unresolved
// implement pick failure in backoff, so an early return does not let another pass's clear close it.
func (p Pass) raisePickFailures(repos []string) {
	for _, repo := range repos {
		if msg, ok := p.Backoff.Failure(pickRepoPrefix(repo)); ok {
			p.Events.Raise(events.PickFailed(repo, msg))
		}
	}
}

// Run runs the pass over the projects of cfg that have a dispatch table. A failure on one
// project or issue is reported in the error, joined with the others, and the pass goes on.
func (p Pass) Run(ctx context.Context, cfg config.Config) error {
	// A project that no longer dispatches drops its pick backoff entries.
	p.Backoff.Prune(func(k string) bool {
		if rest, ok := strings.CutPrefix(k, pickPrefix); ok {
			repo, _, _ := strings.Cut(rest, " ")
			return cfg.Projects[repo].Dispatch != nil
		}
		if repo, ok := strings.CutPrefix(k, pickProjectPrefix); ok {
			return cfg.Projects[repo].Dispatch != nil
		}
		return true
	})
	var repos []string
	for repo, pr := range cfg.Projects {
		if pr.Dispatch != nil {
			repos = append(repos, repo)
		}
	}
	if len(repos) == 0 && len(p.Off) == 0 {
		return nil
	}
	slices.Sort(repos)
	if p.Events == nil {
		p.Events = events.Discard
	}
	opted := repos
	repos = slices.DeleteFunc(slices.Clone(repos), func(repo string) bool { return p.Held[repo] })
	if p.RitualsErr != nil {
		p.raisePickFailures(repos)
		return fmt.Errorf("dispatch: the rituals could not be checked, so nothing is dispatched this tick: %w", p.RitualsErr)
	}

	day, err := p.Notes.Day(ctx)
	if err != nil {
		p.raisePickFailures(repos)
		return fmt.Errorf("dispatch: %w", err)
	}
	r := &run{Pass: p, cfg: cfg, day: day, opted: opted, byRef: map[string][]worklog.Item{}, byID: map[string]worklog.Item{},
		live: map[string][]string{}, owners: map[string]*ownerList{}, candidateOwners: map[string]*ownerList{}, failed: map[string]error{}, pickFailed: map[string]string{}, unlisted: map[string]bool{}, triaged: map[string]triageState{},
		triageRan: map[string]bool{}, triageOpen: map[string]bool{}, triageLater: map[string]bool{}, looked: map[string]bool{}}
	r.gate = newGate(p.Rituals, r.allowedAccounts)
	if r.gate.global != nil {
		r.raisePickFailures(repos)
		return r.say(r.gate.sayGlobal())
	}
	r.paceQuota(ctx)
	for _, it := range day.Items {
		r.byID[it.ID] = it
		if it.Ref != "" {
			r.byRef[it.Ref] = append(r.byRef[it.Ref], it)
		}
		if vocab.AgentRunning(it.State, it.Marker().Ws, it.Phase) || it.State == vocab.InProgress && r.triaging(ctx, it) { // the agents running now
			r.addLive(it.Repo, it.ID)
		}
	}

	// The slots are shared: unblocking (ADR 0015 step 2) goes first and hands what it leaves to
	// the picks (step 3). A threshold on the items waiting in review (step 4) stops the picks
	// only, and goes in front of pick.
	left := slots{global: cfg.Dispatch.Max - len(r.liveAll), project: map[string]int{}}
	for _, repo := range repos {
		left.project[repo] = cfg.Projects[repo].Dispatch.Max - len(r.live[repo])
	}
	r.announceHeld(repos)
	off := r.Profile.Off()
	var outside []triageCandidate // the triages that wait for the picks inside the profile
	if off {
		r.stalledTriages(ctx, repos)
	} else {
		left, outside = r.triageTriageCandidates(ctx, repos, left)
	}
	left = r.unblock(ctx, repos, left)
	held := off
	if off {
		r.clearHold(repos) // it is not the reviews that hold the picks
	} else {
		held = r.holdPicks(repos)
	}
	var cs []candidate
	if !held {
		cs = r.picks(ctx, r.unheld(repos), left)
	}
	n := slices.IndexFunc(cs, func(c candidate) bool { return !c.objective && (c.demoted || !c.inProfile) })
	if n < 0 {
		n = len(cs)
	}
	r.pick(ctx, cs[:n], &left)
	r.startTriages(ctx, outside, &left)
	r.pick(ctx, cs[n:], &left)
	r.settle(repos, !held)
	r.settleStale(repos)
	r.settleTemplates(repos)
	return errors.Join(r.errs...)
}

// humanGated counts the reviews waiting on the developer: the `IN_REVIEW` items of the projects
// with a dispatch table and no `auto_merge` policy (a policy covers the others), with or without
// a `ws=` marker, in whatever section. A batch and its members are one review (ADR 0023).
func (r *run) humanGated(repos []string) int {
	seen := map[string]bool{}
	for _, it := range r.day.Items {
		if it.State == vocab.InReview && slices.Contains(repos, it.Repo) && r.cfg.Projects[it.Repo].AutoMerge == nil {
			seen[cmp.Or(it.Batch, it.ID)] = true
		}
	}
	return len(seen)
}

// humanGatedIn is the part of humanGated that sits in project repo's section.
func (r *run) humanGatedIn(repo string) int { return r.humanGated([]string{repo}) }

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
	limit, n := *r.cfg.Dispatch.MaxInReview, r.humanGated(r.opted)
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

// picks lists the issues of the opted-in projects that step 3 may start, ranked.
func (r *run) picks(ctx context.Context, repos []string, left slots) []candidate {
	var cs []candidate
	for _, repo := range repos {
		pr := r.cfg.Projects[repo]
		capped := r.atCap(repo, left)
		if capped && pr.Linear == nil {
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
	return cs
}

// pickPrefix starts the key of an implement pick's issue in the backoff state, followed by its
// project and ref.
const pickPrefix = "pick "

// pickProjectPrefix starts the key of a project's pick backoff state, entered after consecutive
// failures on distinct issues of that project.
const pickProjectPrefix = "pick-project "

// pickDemoteFailures is how many consecutive implement pick failures demote a due retry below
// untried and first-retry work.
const pickDemoteFailures = 2

// pickRepoPrefix is the backoff key prefix shared by every implement pick of project repo.
func pickRepoPrefix(repo string) string { return pickPrefix + repo + " " }

// pickKey names issue ref of project repo in the backoff state.
func pickKey(repo string, ref tracker.Ref) string { return pickRepoPrefix(repo) + ref.String() }

// pickProjectKey names project repo's project-level pick backoff entry.
func pickProjectKey(repo string) string { return pickProjectPrefix + repo }

const (
	skipDispatchFailed = "its dispatch failed"
	skipTriageFailed   = "the dispatch of its triage failed"
)

// skipBackedOff reports whether issue ref of project repo is still backed off after an earlier
// failed dispatch. When it is, it marks the project as having fresh work waiting, keeps the
// same stale-skip reason so the stale clock does not restart, and prints when it is next tried.
func (r *run) skipBackedOff(repo string, ref tracker.Ref) bool {
	next, ok := r.Backoff.WaitUntil(pickKey(repo, ref))
	if !ok {
		return false
	}
	r.reach(repo, freshWanted)
	r.skipped(ref, repo, skipDispatchFailed)
	if err := r.say(fmt.Sprintf("dispatch: %s: backed off until %s", ref, next.UTC().Format(time.RFC3339))); err != nil {
		r.report(err)
	}
	return true
}

// waitsOnProjectBackoff says once a pass that project repo's picks are backed off until next.
func (r *run) waitsOnProjectBackoff(repo string, next time.Time) {
	r.reach(repo, freshWanted)
	if r.saidProjectBackoff[repo] {
		return
	}
	if r.saidProjectBackoff == nil {
		r.saidProjectBackoff = map[string]bool{}
	}
	r.saidProjectBackoff[repo] = true
	if err := r.say(fmt.Sprintf("dispatch: %s: picks backed off until %s", repo, next.UTC().Format(time.RFC3339))); err != nil {
		r.report(err)
	}
}

// keepFailedSkips keeps the stale-skip clock running for each issue of c that already has an
// unresolved pick or triage failure in backoff, when pick leaves c untried this pass.
func (r *run) keepFailedSkips(c candidate) {
	if c.kind == triage {
		if r.Backoff.Has(triageKey(whichRepoID(c.issue.Ref))) {
			r.skipped(c.issue.Ref, c.repo, skipTriageFailed)
		}
		return
	}
	if c.kind != implement {
		return
	}
	for _, is := range c.starts() {
		if r.Backoff.Has(pickKey(c.repo, is.Ref)) {
			r.skipped(is.Ref, c.repo, skipDispatchFailed)
		}
	}
}

// pick is step 3: it starts the first of cs that the slots left admit, and takes theirs. One that
// finds a cap full is passed over, not the end of the walk: a later one may belong to a project with
// room. So is one whose environment is full, or not prepared for the project, or whose machines are
// all busy, whose slot goes to the next. A pick that fails here keeps its slot for the pass and
// backs off for later ticks; two consecutive failures on distinct issues of a project back off the
// project's picks as well, probing one per wait.
func (r *run) pick(ctx context.Context, cs []candidate, left *slots) {
	for _, c := range cs {
		if c.kind == implement {
			if next, ok := r.Backoff.WaitUntil(pickProjectKey(c.repo)); ok {
				r.waitsOnProjectBackoff(c.repo, next)
				r.keepFailedSkips(c)
				continue
			}
			waits := r.awaits(c.repo, r.machinesKey(c))
			if waits != nil || r.environmentFull(c.repo, r.machinesKey(c)) || r.busy[r.machinesKey(c)] {
				if waits != nil {
					waits.add(c.names()...)
				}
				r.keepFailedSkips(c)
				continue
			}
		}
		if !left.take(c) {
			r.keepFailedSkips(c)
			continue
		}
		err := c.run(ctx)
		switch {
		case errors.Is(err, worklog.ErrFull):
			left.giveBack(c)
			r.waitsOnEnvironment(c.repo, r.machinesKey(c), err)
		case c.kind == implement && errors.Is(err, worklog.ErrNotReady): // a triage starts in no environment
			left.giveBack(c)
			waits := r.waitsOnTemplate(c.repo, err, c.names()...)
			if r.waiting == nil {
				r.waiting = map[string]*unready{}
			}
			r.waiting[r.machinesKey(c)] = waits
		case errors.Is(err, worklog.ErrBusy):
			left.giveBack(c)
			if r.busy == nil {
				r.busy = map[string]bool{}
			}
			if !errors.Is(err, worklog.ErrHomeBusy) { // which says nothing of where other work may go
				r.busy[r.machinesKey(c)] = true
			}
			r.waitsOnMachines(c.repo, err)
		case err == nil && c.kind == triage:
			r.triaged[c.repo] = triageStarted
			r.Backoff.Forget(triageKey(whichRepoID(c.issue.Ref)))
		case err != nil && c.kind == triage:
			r.triaged[c.repo] = triageFailed
			r.Backoff.Fail(triageKey(whichRepoID(c.issue.Ref)))
			r.Events.Raise(events.TriageFailed(c.repo, c.issue.Ref.String(), err))
			r.errs = append(r.errs, err)
			r.skipped(c.issue.Ref, c.repo, skipTriageFailed)
		case err != nil:
			r.pickFail(c.repo, err)
			for _, is := range c.starts() {
				r.Backoff.FailWith(pickKey(c.repo, is.Ref), err.Error())
				r.skipped(is.Ref, c.repo, skipDispatchFailed)
			}
			r.Backoff.FailDistinct(pickProjectKey(c.repo), c.issue.Ref.String(), err.Error())
		}
	}
}

// environmentKey tells the environment of project repo's runs from every other: its name, or the
// project alone when the worklog named none.
func (r *run) environmentKey(repo string) string {
	return cmp.Or(r.cfg.Projects[repo].Environment, repo)
}

// waitsOnEnvironment keeps that the environment the worklog's refusal err names is full, or that of project repo's runs
// when it names none, and says so: once, as nothing more is dispatched into it this pass. A project may have runs in
// others, so the work of the same key (machinesKey), "" for none, waits with it.
func (r *run) waitsOnEnvironment(repo, key string, err error) {
	r.reach(repo, freshStarts) // the worklog asks for the template before it counts the places
	name, ok := vocab.FullEnvironmentIn(err.Error())
	if !ok {
		name = r.environmentKey(repo)
	}
	if r.full == nil {
		r.full = map[string]bool{}
	}
	said := r.full[name]
	r.full[name] = true
	if key != "" {
		r.full[key] = true
	}
	if said {
		return
	}
	first, _, _ := strings.Cut(err.Error(), "\n")
	if err := r.say(fmt.Sprintf("dispatch: %s waits on its environment %s: %s", repo, name, first)); err != nil {
		r.report(err)
	}
}

// environmentFull reports whether the worklog refused a dispatch into the environment of project repo's runs this
// pass for want of room, as it would any other, or one of the same key (machinesKey), "" for none.
func (r *run) environmentFull(repo, key string) bool {
	return r.full[r.environmentKey(repo)] || r.full[key]
}

// awaits is what work of project repo waits to have prepared, as the worklog refused a dispatch this pass that any other
// of that work would be refused as, nil for nothing. That is all of the project's; but of one whose runs each get one of several
// environments, only that of the same key (machinesKey), "" for work that has none.
func (r *run) awaits(repo, key string) *unready {
	switch {
	case r.cfg.Projects[repo].EnvironmentPerRun:
		return r.waiting[key]
	case r.fresh[repo] == freshWaits:
		return r.unready[repo][0]
	}
	return nil
}

// freshState is what a pass learned of a project's work for a new agent in its environment, by which
// settleTemplates clears the template event. A later state wins.
type freshState int

const (
	freshNone   freshState = iota // none was seen
	freshWanted                   // some was seen, or may be there, and was not tried
	freshStarts                   // the project's template is there: a dispatch got past it
	freshWaits                    // a dispatch was refused for want of it
)

// reach keeps that project repo's work for a new agent is at state s, unless it is further.
func (r *run) reach(repo string, s freshState) {
	if r.fresh == nil {
		r.fresh = map[string]freshState{}
	}
	r.fresh[repo] = max(r.fresh[repo], s)
}

// waitsOnTemplate keeps that the environment of project repo's runs is not prepared for it, as the
// worklog's refusal err says, naming the command, and says so once, with the warning that its trunk could not
// be fetched, if any: nothing more of the work that awaits says goes
// into it this pass, and the environment's other projects go on. The project's template event, which
// settleTemplates raises, names each of items, what was refused, and what is added to the wait it returns.
func (r *run) waitsOnTemplate(repo string, err error, items ...string) *unready {
	r.reach(repo, freshWaits)
	u := r.refusedFor(repo, err)
	if i := slices.IndexFunc(r.unready[repo], func(o *unready) bool { return o.what == u.what }); i >= 0 {
		u = r.unready[repo][i]
	} else {
		if r.unready == nil {
			r.unready = map[string][]*unready{}
		}
		r.unready[repo] = append(r.unready[repo], u)
		r.sayTemplate(repo, err)
	}
	u.add(items...)
	return u
}

// refusedFor is what must be prepared for project repo, as the worklog's refusal err says.
func (r *run) refusedFor(repo string, err error) *unready {
	u, ok := vocab.UnpreparedIn(err.Error())
	if !ok {
		u.Environment = r.cfg.Projects[repo].Environment
	}
	u.Repo = repo
	return &unready{what: u, first: events.FirstDo(err.Error())}
}

// waitsOnItsMachine is waitsOnTemplate for the unblock of record id, whose checkout may tie it to the machine that err
// names: that says nothing of where the project's other work may go, which is tried still. It reports false, and does
// nothing, when err names no machine.
func (r *run) waitsOnItsMachine(repo, id string, err error) bool {
	u := r.refusedFor(repo, err)
	if u.what.Machine == "" {
		return false
	}
	u.items = []string{"^" + id}
	r.Events.Raise(u.event())
	r.sayTemplate(repo, err)
	return true
}

// sayTemplate says the worklog's refusal err, with the warning that trunk could not be fetched, if any.
func (r *run) sayTemplate(repo string, err error) {
	said, _, _ := strings.Cut(err.Error(), "\n")
	if _, why, ok := strings.Cut(err.Error(), vocab.RefusalWarning); ok {
		why, _, _ = strings.Cut(why, "\n")
		said += "; warning: " + why
	}
	if err := r.say(fmt.Sprintf("dispatch: %s waits on its template: %s", repo, said)); err != nil {
		r.report(err)
	}
}

// unready is what a project waits for, and the issues and records that do.
type unready struct {
	what  vocab.Unprepared
	first string // events.Wait.First
	items []string
}

// add keeps that items wait for u too.
func (u *unready) add(items ...string) {
	for _, i := range items {
		if !slices.Contains(u.items, i) {
			u.items = append(u.items, i)
		}
	}
}

// maxNamed is how many of what waits an event names.
const maxNamed = 5

// title is u's items for an event, the first of them alone when there are many.
func (u unready) title() string {
	if more := len(u.items) - maxNamed; more > 0 {
		return fmt.Sprintf("%s and %d more", strings.Join(u.items[:maxNamed], ", "), more)
	}
	return strings.Join(u.items, ", ")
}

func (u unready) event() events.Event {
	e := events.TemplateMissing(u.what, u.title())
	e.Wait.First = u.first
	return e
}

// settleTemplates raises the template event of each project that waits for one (waitsOnTemplate), naming what does,
// which wins over any clear of it. It clears the event of each project whose dispatch was not refused for want of
// its template (waitsOnTemplate), or that has nothing waiting: all its
// issues were listed, no work seen was held back untried and nothing failed. Of any other the pass
// cannot tell, and the event stays. It stays too while a run awaits the worklog's refresh, which
// alone knows what for: the run may have been claimed in another environment, of which a dispatch
// into the project's present one proves nothing. Nor does a dispatch of a project whose runs each get one of several
// environments: it may have gone into another than the event's. That one closes once the tick's upkeep finds what it names
// there, which it never looks for with the worklog's [prepare] auto off: the event of a project with steady work may then
// outlast a preparation by hand, until a pass finds no work or the refresh starts a run there. An unblock in backoff had
// nothing to do at its last check. The events of the projects the pass does not visit are the tick's to clear.
func (r *run) settleTemplates(repos []string) {
	for _, repo := range repos {
		switch st := r.fresh[repo]; {
		case st == freshWaits:
			for _, u := range r.unready[repo] {
				r.Events.Raise(u.event())
			}
		case events.AwaitsRefresh(r.day.Items, repo):
		case st == freshStarts && !r.cfg.Projects[repo].EnvironmentPerRun, st == freshNone && r.looked[repo] && r.failed[repo] == nil && r.pickFailed[repo] == "":
			r.Events.Clear(events.Template, repo)
		}
	}
}

// machinesKey tells the machines c may go to from those of other work: its project's pool, less what its
// tier, which needs a harness there, and the needs its issues' labels add rule out. Work of one key waits
// together, and an issue that needs one busy machine holds back none that another could take.
func (r *run) machinesKey(c candidate) string {
	var labels []string
	for _, is := range c.starts() {
		labels = append(labels, is.Labels...)
	}
	return strings.Join(append([]string{c.repo, c.tier}, vocab.Needs(labels, r.cfg.NeedsLabelPrefix)...), "\n")
}

// waitsOnMachines says that work of project repo waits on its machines, as the worklog's refusal err
// has it: once a tick for the project, whatever waits.
func (r *run) waitsOnMachines(repo string, err error) {
	if r.saidBusy[repo] {
		return
	}
	if r.saidBusy == nil {
		r.saidBusy = map[string]bool{}
	}
	r.saidBusy[repo] = true
	r.reach(repo, freshWanted) // a machine may be asked for before the template is, so this says nothing of it
	first, _, _ := strings.Cut(err.Error(), "\n")
	if err := r.say(fmt.Sprintf("dispatch: %s waits on its machines: %s", repo, first)); err != nil {
		r.report(err)
	}
}

// skipped keeps that the ready issue ref of project repo was skipped for reason, which is
// unexpected. Every skip that is not said here is an expected one: a cap, an environment's
// or a machine's included, a template not made, a quota, a preflight, an open blocker, a claimed record, a ritual, or its project
// switched off.
func (r *run) skipped(ref tracker.Ref, repo, reason string) {
	r.skips = append(r.skips, stale.Skip{Ref: ref.String(), ID: vocab.RecordID(ref), Repo: repo, Reason: reason})
}

// settleStale raises an event for each issue overdue among the skipped ones, and clears the open
// ones of the others, in the projects the pass looked at or that are switched off.
func (r *run) settleStale(repos []string) {
	looked := func(repo string) bool { return r.looked[repo] || slices.Contains(r.Off, repo) }
	for _, o := range r.Stale.Update(r.skips, looked) {
		r.Events.Raise(events.Stale(o.Repo, o.ID, o.Ref, o.Reason, o.Since))
	}
	// A raise wins over a clear.
	for _, repo := range slices.Concat(repos, r.Off) {
		if !looked(repo) {
			continue
		}
		for _, kind := range events.OpenStale(r.day.Items, repo) {
			r.Events.Clear(kind, repo)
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
		} else if msg, ok := r.Backoff.Failure(pickRepoPrefix(repo)); ok {
			r.Events.Raise(events.PickFailed(repo, msg))
		} else if msg := r.pickFailed[repo]; msg != "" {
			r.Events.Raise(events.PickFailed(repo, msg))
		} else {
			r.Events.Clear(events.Error, repo)
		}
		st := r.triaged[repo]
		looked := picked || r.triageRan[repo] // the triage pass runs whether the picks are held or not
		if looked && !r.triageOpen[repo] && st != triageFailed && st != triagePending && !r.unlisted[repo] {
			r.Events.Clear(events.Triage, repo)
		}
	}
}

// addLive records that id holds a running agent slot in project repo and globally.
func (r *run) addLive(repo, id string) {
	r.live[repo] = append(r.live[repo], id)
	r.liveAll = append(r.liveAll, id)
}

// giveSlot undoes the last takeSlot, of project repo.
func (r *run) giveSlot(left *slots, repo string) {
	left.global++
	left.project[repo]++
	r.live[repo] = r.live[repo][:len(r.live[repo])-1]
	r.liveAll = r.liveAll[:len(r.liveAll)-1]
}

// takeSlot consumes one slot of left (global and project) and records id as holding it.
func (r *run) takeSlot(left *slots, repo, id string) {
	left.global--
	left.project[repo]--
	r.addLive(repo, id)
}

// atCap reports whether project repo is at the global cap or its own cap, and writes one line
// naming the project, which cap, the count against it, and the ids of the records holding the slots.
func (r *run) atCap(repo string, left slots) bool {
	var which string
	var limit int
	var ids []string
	switch {
	case left.global <= 0:
		which, limit, ids = "global", r.cfg.Dispatch.Max, r.liveAll
	case left.project[repo] <= 0:
		which, limit, ids = "project", r.cfg.Projects[repo].Dispatch.Max, r.live[repo]
	default:
		return false
	}
	held := slices.Clone(ids)
	slices.Sort(held)
	for i, id := range held {
		held[i] = "^" + id
	}
	line := fmt.Sprintf("dispatch: %s: at %s cap (%d/%d)", repo, which, len(held), limit)
	if len(held) > 0 {
		line += ": " + strings.Join(held, ", ")
	}
	if err := r.say(line); err != nil {
		r.report(err)
	}
	return true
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
	opted   []string                  // the projects with a dispatch table, those Held included
	byRef   map[string][]worklog.Item // the open records by ref
	byID    map[string]worklog.Item
	live    map[string][]string   // ids of running agents (IN_PROGRESS) by project
	gate    gate                  // what the due rituals hold back
	liveAll []string              // ids of all running agents (IN_PROGRESS)
	owners  map[string]*ownerList // each wildcard owner's one search of the pass
	// candidateOwners is each wildcard owner's one listing of triage candidates of the pass.
	candidateOwners map[string]*ownerList
	errs            []error
	// full holds the environments the worklog refused a dispatch into for want of room (environmentKey), and the work
	// it refused so (machinesKey).
	full map[string]bool
	// fresh is how far each project's work for a new agent got (settleTemplates).
	fresh map[string]freshState
	// unready is what each project at freshWaits waits for, in the order refused.
	unready map[string][]*unready
	// waiting is which of them the picks of a key wait for (machinesKey, awaits).
	waiting map[string]*unready
	// busy holds the work the worklog refused for want of a free machine (machinesKey), and saidBusy
	// the projects the report has said it of.
	busy, saidBusy map[string]bool
	// saidPreflight holds the failing harnesses whose hold the report has said, by worklog.PreflightKey.
	saidPreflight map[string]bool
	// saidProjectBackoff holds the projects whose project-level pick backoff line was printed this pass.
	saidProjectBackoff map[string]bool
	failed             map[string]error       // the first non-pick failure of each project, which the error event names
	pickFailed         map[string]string      // the first pick failure of each project this pass, for when Backoff is nil
	triaged            map[string]triageState // what the pass found of each project's triage dispatch
	// unlisted holds the projects whose issues the pass could not list: it cannot tell their
	// triage is clear.
	unlisted map[string]bool
	// triageRan holds the projects the triage pass started a triage in, and triageOpen those it
	// left one in: held, capped or failed.
	triageRan, triageOpen map[string]bool
	// triageStarts counts what startTriages started this pass, up to MaxTriageStarts, and triageLater
	// holds the projects it starts nothing more in.
	triageStarts int
	triageLater  map[string]bool
	// skips are the ready issues skipped for an unexpected reason, and looked the projects whose
	// ready issues were all listed (settleStale).
	skips  []stale.Skip
	looked map[string]bool
	// statuses are rex's agents' statuses by pane, read once when the unblock step first needs them.
	statuses map[string]string
	// budgets is each quota's budget as read this tick, and tierHolds each tier's quota hold
	// within a perimeter, once resolved (quota.go).
	budgets   map[quota.Quota]quota.Budget
	tierHolds map[holdKey]*tierHold
}

func (r *run) report(err error) { r.errs = append(r.errs, err) }

// fail is report for a failure of project repo's pass.
func (r *run) fail(repo string, err error) {
	r.report(err)
	if r.failed[repo] == nil {
		r.failed[repo] = err
	}
}

// pickFail is report for a failed implement pick of project repo.
func (r *run) pickFail(repo string, err error) {
	r.report(err)
	if r.pickFailed[repo] == "" {
		r.pickFailed[repo] = err.Error()
	}
}

// issues lists the new work of project repo: its Linear team's or Jira project's issues when it
// has one, else its own repo's.
func (r *run) issues(ctx context.Context, repo string) ([]tracker.Issue, error) {
	pr := r.cfg.Projects[repo]
	filter := r.cfg.ProjectFilter(repo)
	if pr.Linear != nil {
		if r.Linear == nil {
			return nil, errors.New("linear is not available")
		}
		return r.Linear.Ready(ctx, pr.Linear.Team, filter)
	}
	if pr.Jira != nil {
		if r.Jira == nil {
			return nil, errors.New("jira is not available")
		}
		return r.Jira.Ready(ctx, pr.Jira.Project, filter)
	}
	if r.GitHub == nil {
		return nil, errors.New("gh is not available")
	}
	if owner := r.cfg.FromWildcard[repo]; owner != "" && tracker.AsOwner(r.GitHub, repo, owner) {
		if _, ok := r.GitHub.(tracker.OwnerReader); ok {
			return r.ownerReady(ctx, owner, repo, filter)
		}
	}
	if r.Ready == nil {
		return r.GitHub.Ready(ctx, repo, filter)
	}
	// The listing's key is the project. The signature is the filter, so a changed filter lists in full.
	return r.Ready.List(repo, r.filterSig(repo, filter), func(since time.Time) ([]tracker.Issue, error) {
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

// byRepo splits an owner's listing by repo, or keeps why it failed.
func byRepo(all []tracker.Issue, err error) *ownerList {
	l := &ownerList{byRepo: map[string][]tracker.Issue{}, err: err}
	for _, is := range all {
		key := strings.ToLower(is.Ref.Repo)
		l.byRepo[key] = append(l.byRepo[key], is)
	}
	return l
}

// of is the listing's issues of repo, each under the project's own spelling, which its items'
// refs use.
func (l *ownerList) of(repo string) ([]tracker.Issue, error) {
	if l.err != nil {
		return nil, l.err
	}
	issues := slices.Clone(l.byRepo[strings.ToLower(repo)])
	for i := range issues {
		issues[i].Ref.Repo = repo
	}
	return issues, nil
}

// filterSig names the filter of a listing of project, an owner/repo or `<owner>/*`, in readystate, and the
// identity it is read as: a listing kept under another is full, since another login may see other issues.
func (r *run) filterSig(project string, f tracker.Filter) string {
	return fmt.Sprintf("%q %q", f.Assignees, f.GitHub) + readAs(r.GitHub, project)
}

// readAs is the part of a readystate signature that names the identity reader reads project as, "" for the default.
func readAs(reader any, project string) string {
	if i, ok := reader.(tracker.Identified); ok {
		if who := i.Identity(project); who != "" {
			return " as " + who
		}
	}
	return ""
}

// ownerReady is the ready issues of repo, a project that came from owner's wildcard. The first
// such repo asked for makes the pass's one search of the owner's issues (all projects of a
// wildcard share its filter), and the others are answered from it: the search lists every repo of
// the owner, and only those the wildcard opted in, which a repo with no checkout is not, are kept.
func (r *run) ownerReady(ctx context.Context, owner, repo string, filter tracker.Filter) ([]tracker.Issue, error) {
	l, ok := r.owners[owner]
	if !ok {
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
			all, err = r.Ready.List(owner+"/*", r.filterSig(owner+"/*", filter), list)
		}
		l = byRepo(all, err)
		r.owners[owner] = l
	}
	return l.of(repo)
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

// candidates are what project repo gives the pass to dispatch: its shared tracker's issues, and its
// private tracker's tasks when it has one, in one list. Related issues are grouped, each group of
// two or more one candidate (ADR 0023); a private task, whose listing gives no links, is not. A
// Linear issue belongs to repo when the resolver says so, and when it resolves to none, to a triage
// when repo is the first of the candidates that opted in, so one project's pass handles it. A
// failure of one tracker is reported and leaves the other's work in.
func (r *run) candidates(ctx context.Context, repo string) []candidate {
	var cs []candidate
	issues, err := r.issues(ctx, repo)
	listed := err == nil
	if err != nil {
		r.fail(repo, fmt.Errorf("dispatch: %s: %w", repo, err))
		r.unlisted[repo] = true
	} else {
		r.noteReady(repo, issues)
	}
	keepPick := map[string]bool{}
	var ms []member
	for _, is := range issues {
		if slices.Contains(is.Labels, tracker.LabelHuman) {
			continue // the supervised mode: never picked
		}
		if is.Ref.Linear() {
			mine, enabled := r.place(ctx, repo, is)
			if len(enabled) > 0 && !r.waits(ctx, repo, is) {
				if c, ok := r.triage(ctx, enabled, is); ok {
					cs = append(cs, c)
				}
			}
			if !mine {
				continue
			}
		}
		if m, ok, readErr := r.member(ctx, repo, is); readErr {
			keepPick[pickKey(repo, is.Ref)] = true
		} else if ok {
			if !m.running {
				keepPick[pickKey(repo, is.Ref)] = true
			}
			ms = append(ms, m)
		}
	}
	cs = append(cs, r.grouped(ctx, repo, ms)...)
	tasks, err := r.privateIssues(ctx, repo)
	r.looked[repo] = listed && err == nil
	if err != nil {
		r.fail(repo, fmt.Errorf("dispatch: %s: %w", repo, err))
		r.unlisted[repo] = true
	} else if r.cfg.Projects[repo].Private != nil {
		r.noteReady("private "+repo, tasks)
	}
	for _, is := range tasks {
		if slices.Contains(is.Labels, tracker.LabelHuman) {
			continue
		}
		if m, ok, readErr := r.member(ctx, repo, is); readErr {
			keepPick[pickKey(repo, is.Ref)] = true
		} else if ok && !m.running {
			keepPick[pickKey(repo, is.Ref)] = true
			if r.skipBackedOff(repo, is.Ref) {
				continue
			}
			if c, ok := r.implement(m); ok {
				cs = append(cs, c)
			}
		}
	}
	if r.looked[repo] {
		prefix := pickRepoPrefix(repo)
		r.Backoff.Prune(func(k string) bool {
			return !strings.HasPrefix(k, prefix) || keepPick[k]
		})
		if _, ok := r.Backoff.Failure(prefix); !ok {
			r.Backoff.Forget(pickProjectKey(repo))
		}
	}
	return cs
}

// waits reports whether issue is has an open blocker, which holds it back, and says so.
func (r *run) waits(ctx context.Context, repo string, is tracker.Issue) bool {
	on, err := r.openBlockers(ctx, is, nil)
	if err != nil {
		r.fail(repo, err)
		r.skipped(is.Ref, repo, "its blockers could not be read")
		return true
	}
	if len(on) == 0 {
		r.release(is)
		return false
	}
	r.sayWaits(is, on[0])
	return true
}

// openBlockers are the open blockers of issue is: those in the set in (by refKey), which the
// listing has just shown open, or the first one outside it alone, as one is enough to hold the
// issue. A blocker outside that the listing saw as open is read again (a GitHub one through the
// ETag cache, which a 304 makes free), as it may have closed without the issue changing, so that
// the issue is picked on the first pass after its last blocker closes.
func (r *run) openBlockers(ctx context.Context, is tracker.Issue, in map[string]bool) ([]tracker.Ref, error) {
	var inside []tracker.Ref
	for _, b := range is.BlockedBy {
		if b.State != tracker.Open {
			continue
		}
		if in[refKey(b.Ref)] {
			inside = append(inside, b.Ref)
			continue
		}
		if b.Ref.GitHub() && r.GitHub != nil {
			cur, err := r.GitHub.Issue(ctx, b.Ref)
			if err != nil {
				return nil, fmt.Errorf("dispatch: %s: blocker %s: %w", is.Ref, b.Ref, err)
			}
			if cur.State != tracker.Open {
				continue
			}
		}
		return []tracker.Ref{b.Ref}, nil
	}
	return inside, nil
}

// sayWaits says that issue is waits on blocker on, on the first pass that holds it.
func (r *run) sayWaits(is tracker.Issue, on tracker.Ref) {
	if r.Ready == nil || r.Ready.Announce(is.Ref.String()) {
		if err := r.say(fmt.Sprintf("dispatch: %s waits on %s", is.Ref, on)); err != nil {
			r.report(err)
		}
	}
}

// release forgets that issue is was said to wait.
func (r *run) release(is tracker.Issue) {
	if r.Ready != nil {
		r.Ready.Release(is.Ref.String())
	}
}

// place says whose a Linear issue listed under project repo is: repo's own (mine), or, when no repo
// claims it and repo is the first of its candidates that opted in, repo's to triage among enabled.
func (r *run) place(ctx context.Context, repo string, is tracker.Issue) (mine bool, enabled []string) {
	// The note section holding the issue's work item is the resolver's first step.
	var section string
	if items := r.byRef[is.Ref.String()]; len(items) == 1 {
		section = items[0].Repo
	}
	res := resolve.Resolve(resolve.Issue{Issue: is, LinearProject: is.Project}, section, r.cfg)
	if res.Resolved() {
		r.closeAnswered(ctx, is, res.Repo)
		return res.Repo == repo, nil
	}
	for _, c := range res.Candidates {
		if r.cfg.Projects[c].Dispatch != nil {
			enabled = append(enabled, c)
		}
	}
	if len(enabled) == 0 || enabled[0] != repo {
		return false, nil
	}
	return false, enabled
}

// member is an issue of a project that is free to start, or that an agent works alone.
type member struct {
	candidate        // with no run yet
	id        string // its TODO record, "" for none
	tier      string // its record's tier, else the one its label or project gives
	batch     string // a batch of bosun's its record is in that was never started, "" for none
	reopen    bool   // its record is finished, to reopen as the issue's: a triage one (ADR 0027), or its own
	// reopened is when the issue was reopened on its tracker, zero for a triage record; keepTier
	// keeps the reopened record's own tier.
	reopened time.Time
	keepTier bool
	running  bool // an agent works it alone: it is not to start, but holds its group (ADR 0023)
}

// objective reports whether an unsettled objective of today's note names issue is.
func (r *run) objective(is tracker.Issue) bool {
	return slices.ContainsFunc(r.day.Objectives, func(o worklog.Objective) bool {
		return !vocab.Terminal(o.State) && mentions(o.Text, is)
	})
}

// member is the claim check (ADR 0021) of issue is, in project repo: the record of its ref,
// whatever the day it was made. Only a TODO record, the backlog, or none at all is new work. Any
// other leaves the issue alone, as does a batch that is not this pass's to remake. readErr is true
// when the record or reopen state could not be read, so the caller keeps any backoff entry.
func (r *run) member(ctx context.Context, repo string, is tracker.Issue) (m member, ok, readErr bool) {
	pr := r.cfg.Projects[repo]
	ref := is.Ref.String()
	m = member{candidate: candidate{kind: implement, repo: repo, issue: is, weight: pr.Dispatch.Weight,
		objective: r.objective(is), inProfile: r.Profile.Has(repo)}}
	m.tier, _, _, _ = tierOf(is, pr.Dispatch.Tier)
	switch items := r.byRef[ref]; {
	case len(items) == 0:
		// day_read lists the open records only: a closed one for the ref, DONE or DROPPED, is
		// the issue's work finished or given up, and a ready label left on it does not reopen it:
		// only a finished triage, or an issue reopened on its tracker, is work again.
		closed, err := r.recordOf(ctx, worklog.RecordBy{Ref: ref})
		switch {
		case err != nil:
			r.fail(repo, fmt.Errorf("dispatch: %s: %w", ref, err))
			r.skipped(is.Ref, repo, "its record could not be read")
			return member{}, false, true
		case closed == nil:
		case !closed.Reopenable(vocab.ByBosun):
			r.skipClaimed(repo, is.Ref, *closed)
			return member{}, false, false
		case closed.Kind == vocab.KindTriage:
			m.reopen = true // the triage is finished, not the issue's work (ADR 0027)
		default:
			// Its work is finished, unless the issue was reopened since (spec §4.3).
			at, err := r.reopenedSince(ctx, is.Ref, *closed)
			if err != nil {
				r.fail(repo, fmt.Errorf("dispatch: %s: %w", ref, err))
				r.skipped(is.Ref, repo, "whether it was reopened could not be read")
				return member{}, false, true
			}
			if at.IsZero() {
				r.skipClaimed(repo, is.Ref, *closed)
				return member{}, false, false
			}
			m.reopen, m.reopened = true, at
			m.tier, m.keepTier = cmp.Or(closed.Tier, m.tier), closed.Tier != ""
		}
	case len(items) == 1 && items[0].State == vocab.Todo && !items[0].Marked() && items[0].Kind == vocab.KindIssue:
		it := items[0] // the backlog's: a record made by a pick whose dispatch failed, or by hand
		m.id, m.tier = it.ID, cmp.Or(it.Tier, m.tier)
		if b, open := r.byID[it.Batch]; open {
			if b.Claimed() || !strings.HasPrefix(b.ID, batchPrefix) {
				// Someone else's plan, or a batch that has started: the issue is its to run.
				if err := r.say(fmt.Sprintf("dispatch: %s: skipped: ^%s is in the batch ^%s, which is %s", ref, it.ID, b.ID, b.State)); err != nil {
					r.report(err)
				}
				if !b.Claimed() { // a batch of the developer's, which nothing has started
					r.skipped(is.Ref, repo, fmt.Sprintf("^%s is in the batch ^%s, which is %s and not bosun's to start", it.ID, b.ID, b.State))
				}
				return member{}, false, false
			}
			m.batch = b.ID
		}
	case len(items) == 1 && items[0].State == vocab.Todo && !items[0].Marked():
		// A TODO record of another kind, a triage or a decision, is not work bosun starts. The issue
		// is ready, so refresh should have closed a triage one: that is a fault.
		why := fmt.Sprintf("is a TODO %s record, not an issue, so it is not bosun's to start", items[0].Kind)
		if items[0].Kind == vocab.KindTriage {
			why = "is a TODO triage record of a ready issue: its triage record was not closed"
		}
		if err := r.say(fmt.Sprintf("dispatch: %s: skipped: ^%s %s", ref, items[0].ID, why)); err != nil {
			r.report(err)
		}
		r.skipped(is.Ref, repo, fmt.Sprintf("^%s is a TODO %s record, not an issue", items[0].ID, items[0].Kind))
		return member{}, false, false
	default:
		// A record past TODO, or a dispatch, is no new work. Of several, one that an agent or the
		// developer works is the one that says why.
		it := items[0]
		if i := slices.IndexFunc(items, worked); i >= 0 {
			it = items[i]
		}
		r.skipClaimed(repo, is.Ref, it)
		m.running = slices.ContainsFunc(items, r.runsAlone)
		return m, m.running, false
	}
	return m, true, false
}

// reopenedSince is when issue ref was reopened on its tracker, when that is a reopening that the
// finished record it has not answered: on or after the day it closed, and later than the one bosun
// last reopened it for, so that work that finishes and leaves its issue open is not started again.
// Zero otherwise, and for a tracker that does not tell.
func (r *run) reopenedSince(ctx context.Context, ref tracker.Ref, it worklog.Item) (time.Time, error) {
	trk := r.GitHub
	switch {
	case ref.Linear():
		trk = r.Linear
	case ref.Jira():
		trk = r.Jira
	case ref.Beadwork():
		trk = r.Beadwork
	}
	reader, ok := trk.(tracker.ReopenReader)
	if !ok {
		return time.Time{}, nil
	}
	at, err := reader.ReopenedAt(ctx, ref)
	if err != nil || at.IsZero() || at.UTC().Format(time.DateOnly) < it.Closed {
		return time.Time{}, err
	}
	if last, err := time.Parse(time.RFC3339, it.Reopened); err == nil && !at.After(last) {
		return time.Time{}, nil
	}
	return at, nil
}

// worked reports whether an agent or the developer works record it, which is why an issue that
// has it is expected to be left alone: it is claimed, and not finished.
func worked(it worklog.Item) bool { return it.Claimed() && !vocab.Terminal(it.State) }

// runsAlone reports whether an agent works item it on its own, not as a member of a started batch.
func (r *run) runsAlone(it worklog.Item) bool {
	b, open := r.byID[it.Batch]
	return it.State == vocab.InProgress && (!open || !b.Claimed())
}

// holds reports whether a due ritual or an account's quota holds back work of tier in project
// repo, and says so of what. The project's own tier held the whole project back already
// (announceHeld); another may have no channel off a harness a ritual holds back.
func (r *run) holds(repo, tier, what string) bool {
	why, held := r.quotaHolds(repo, tier)
	if !held && tier != r.cfg.Projects[repo].Dispatch.Tier {
		var rit worklog.Ritual
		if rit, held = r.gate.holds(repo, tier); held {
			why = describe(rit)
		}
	}
	if held {
		if err := r.say(fmt.Sprintf("dispatch: %s: held back: %s", what, why)); err != nil {
			r.report(err)
		}
	}
	return held
}

// implement is the candidate that starts the work of m alone: a new work item and its fresh
// dispatch, or the fresh dispatch of the `TODO` item an earlier pass left.
func (r *run) implement(m member) (candidate, bool) {
	r.reach(m.repo, freshWanted)
	ref := m.issue.Ref.String()
	tier, _, _, _ := tierOf(m.issue, r.cfg.Projects[m.repo].Dispatch.Tier)
	// The preflight is asked of the channel the record itself resolves to: its own tier, and the
	// one it last ran on.
	prev, own := r.byID[m.id], m.tier
	if m.id != "" {
		own = prev.Tier
	}
	if r.holds(m.repo, tier, ref) || r.preflightHolds(m.repo, own, prev.Marker()) {
		return candidate{}, false
	}
	c := m.candidate
	c.tier = own
	c.demoted = r.Backoff.Failures(pickKey(m.repo, m.issue.Ref)) >= pickDemoteFailures
	c.run = func(ctx context.Context) error {
		id, err := r.ensureRecord(ctx, m)
		if err != nil {
			return err
		}
		if id == "" {
			r.Backoff.Forget(pickKey(m.repo, m.issue.Ref))
			return nil
		}
		if err := r.dropBatch(ctx, m.batch); err != nil {
			return fmt.Errorf("dispatch: %s: %w", ref, err)
		}
		if err := r.Notes.Dispatch(ctx, id, worklog.Fresh); err != nil {
			if errors.Is(err, worklog.ErrClaimed) {
				// Someone claimed it since the read: the work is theirs, which is no failure.
				r.Backoff.Forget(pickKey(m.repo, m.issue.Ref))
				return r.say(fmt.Sprintf("dispatch: %s: skipped: ^%s was claimed meanwhile", ref, id))
			}
			return fmt.Errorf("dispatch: %s: ^%s stays TODO: %w", ref, id, err)
		}
		r.changed()
		r.reach(m.repo, freshStarts)
		r.Backoff.Forget(pickKey(m.repo, m.issue.Ref))
		r.Backoff.Forget(pickProjectKey(m.repo))
		return r.say(fmt.Sprintf("dispatch: %s: dispatched ^%s in %s", ref, id, m.repo))
	}
	return c, true
}

// ensureRecord is the id of m's TODO record, made now when it has none; "" when it was claimed
// between the read and the write, which it says.
func (r *run) ensureRecord(ctx context.Context, m member) (string, error) {
	if m.id != "" {
		return m.id, nil
	}
	ref := m.issue.Ref.String()
	n := worklog.NewItem{
		Repo: m.repo, Kind: vocab.KindIssue, Title: title(m.issue.Title, ref), Ref: ref,
		Reopen: m.reopen, Unattended: m.reopen,
	}
	if !m.keepTier {
		n.Tier = r.tier(m.issue, r.cfg.Projects[m.repo].Dispatch.Tier)
	}
	if !m.reopened.IsZero() {
		n.Reopened = m.reopened.UTC().Format(time.RFC3339Nano)
	}
	it, err := r.Notes.UpsertItem(ctx, n)
	if err != nil {
		return "", fmt.Errorf("dispatch: %s: %w", ref, err)
	}
	if it.Claimed() {
		r.skipClaimed(m.repo, m.issue.Ref, it)
		return "", nil
	}
	return it.ID, nil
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

// skipClaimed says that the issue ref of project repo is left alone because its record is
// claimed, marked or finished. Only the first is expected.
func (r *run) skipClaimed(repo string, ref tracker.Ref, it worklog.Item) {
	why := it.State
	if it.State == vocab.Todo {
		switch m := it.Marker(); {
		case m.Ws != "":
			why += " with ws " + m.Ws
		case m.Pane != "":
			why += " with pane " + m.Pane + " from a send"
		}
	}
	if vocab.Terminal(it.State) {
		why += fmt.Sprintf(" (to start it: worklog note item '{\"id\":\"%s\",\"reopen\":true,\"kind\":\"issue\"}')", it.ID)
	}
	if err := r.say(fmt.Sprintf("dispatch: %s: skipped: ^%s is %s", ref, it.ID, why)); err != nil {
		r.report(err)
	}
	if !worked(it) {
		r.skipped(ref, repo, fmt.Sprintf("^%s is %s", it.ID, why))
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
//   - an `IN_PROGRESS` item whose pane rex shows neither working nor blocked: moved to `WAITING`
//     with `stalled:`;
//   - otherwise the agent is working, or the developer has been asked: nothing.
func (r *run) triage(ctx context.Context, enabled []string, is tracker.Issue) (candidate, bool) {
	repo := enabled[0]
	pr := r.cfg.Projects[repo]
	ref := is.Ref.String()
	id := whichRepoID(is.Ref)
	key := triageKey(id)
	t, have := r.byID[id]
	if !have {
		// A closed triage record is not listed: the question is settled, or the developer dropped it.
		if closed, err := r.recordOf(ctx, worklog.RecordBy{ID: id}); err != nil {
			r.fail(repo, fmt.Errorf("dispatch: %s: %w", is.Ref, err))
			r.skipped(is.Ref, repo, "its triage record could not be read")
			return candidate{}, false
		} else if closed != nil {
			r.Backoff.Forget(key)
			if !worked(*closed) {
				r.skipped(is.Ref, repo, fmt.Sprintf("no project resolves it, and its triage ^%s is %s", closed.ID, closed.State))
			}
			return candidate{}, false
		}
	}
	needsInfo := slices.Contains(is.Labels, LabelNeedsInfo)
	ident := is.Ref.Team + "-" + strconv.Itoa(is.Ref.N)
	switch {
	case have && vocab.Terminal(t.State):
		r.Backoff.Forget(key)
		r.skipped(is.Ref, repo, fmt.Sprintf("no project resolves it, and its triage ^%s is %s", t.ID, t.State))
		return candidate{}, false
	case have && t.State == vocab.Waiting:
		r.Backoff.Forget(key)
		return candidate{}, false
	case needsInfo:
		r.Backoff.Forget(key)
		r.ask(ctx, repo, id, ident, is, have)
		return candidate{}, false
	case have && t.State == vocab.InProgress:
		r.Backoff.Forget(key)
		t, _, err := r.stalledTriage(ctx, t, ref)
		r.byID[id] = t
		if err != nil {
			r.fail(repo, fmt.Errorf("dispatch: %s: %w", ref, err))
		}
		return candidate{}, false
	case have && t.Marked():
		r.Backoff.Forget(key)
		return candidate{}, false // its agent is working
	}
	if _, held := r.quotaHolds(repo, pr.Dispatch.Tier); held {
		return candidate{}, false // the triage agent has no channel with headroom
	}
	if r.Backoff.Waiting(key) {
		r.triageOpen[repo] = true
		r.skipped(is.Ref, repo, skipTriageFailed)
		return candidate{}, false
	}
	c := candidate{kind: triage, repo: repo, issue: is, weight: pr.Dispatch.Weight,
		objective: r.Profile.InForce() && r.objective(is), // with no profile, a triage ranks by the rest alone
		inProfile: slices.ContainsFunc(enabled, r.Profile.Has)}
	c.run = func(ctx context.Context) error {
		if !have {
			_, err := r.Notes.UpsertItem(ctx, worklog.NewItem{
				ID: id, Repo: repo, Kind: vocab.KindTriage, Title: "Triage " + ident + ": which repo?",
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
		r.changed()
		return r.say(fmt.Sprintf("dispatch: %s: no repo; dispatched a triage agent ^%s via %s", ref, id, repo))
	}
	return c, true
}

// ask moves the triage item id to `WAITING` with [Question] (creating it first when the note has
// none), so the developer is asked which repo the issue belongs to.
func (r *run) ask(ctx context.Context, repo, id, ident string, is tracker.Issue, have bool) {
	ref := is.Ref.String()
	if !have {
		it := worklog.NewItem{ID: id, Repo: repo, Kind: vocab.KindTriage,
			Title: ident + ": " + title(is.Title, ident) + " (" + is.URL + ")"}
		if _, err := r.Notes.UpsertItem(ctx, it); err != nil {
			r.fail(repo, fmt.Errorf("dispatch: %s: %w", ref, err))
			r.skipped(is.Ref, repo, "no project resolves it, and the question could not be asked")
			return
		}
	}
	asked, err := r.Notes.Transition(ctx, id, vocab.Waiting, Question)
	if err != nil {
		r.fail(repo, fmt.Errorf("dispatch: %s: ^%s stays as it was: %w", ref, id, err))
		r.skipped(is.Ref, repo, "no project resolves it, and the question could not be asked")
		return
	}
	r.byID[id] = asked
	if err := r.say(fmt.Sprintf("dispatch: %s: no repo, and the triage could not decide; ^%s asks which", ref, id)); err != nil {
		r.report(err)
	}
}

// closeAnswered closes the triage item of an issue that now has a repo, whether it was `WAITING`
// or `IN_PROGRESS` with a stopped agent: the question is answered.
func (r *run) closeAnswered(ctx context.Context, is tracker.Issue, repo string) {
	id := whichRepoID(is.Ref)
	r.Backoff.Forget(triageKey(id))
	t, ok := r.byID[id]
	if !ok {
		return
	}
	switch t.State {
	case vocab.Waiting:
	case vocab.InProgress:
		stopped, err := r.stopped(ctx, t.Marker())
		if err != nil {
			r.report(fmt.Errorf("dispatch: %s: ^%s stays %s: %w", is.Ref, id, t.State, err))
			return
		}
		if !stopped {
			return
		}
	default:
		return
	}
	closed, err := r.Notes.Transition(ctx, id, vocab.Done, "answered: "+is.Ref.String()+" belongs to "+repo)
	if err != nil {
		r.report(fmt.Errorf("dispatch: %s: ^%s stays %s: %w", is.Ref, id, t.State, err))
		return
	}
	r.byID[id] = closed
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

// whichRepoID is the id of the record, one with no ref, that asks which repo a Linear issue
// belongs to: named after the issue's identifier, `which-repo-eng-412`.
func whichRepoID(ref tracker.Ref) string { return whichRepoPrefix + vocab.Branch(ref) }

const whichRepoPrefix = "which-repo-"
