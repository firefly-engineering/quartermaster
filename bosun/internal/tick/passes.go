package tick

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/firefly-engineering/quartermaster/bosun/internal/automerge"
	"github.com/firefly-engineering/quartermaster/bosun/internal/config"
	"github.com/firefly-engineering/quartermaster/bosun/internal/dispatch"
	"github.com/firefly-engineering/quartermaster/bosun/internal/events"
	"github.com/firefly-engineering/quartermaster/bosun/internal/worklog"
	"github.com/firefly-engineering/quartermaster/internal/private"
	"github.com/firefly-engineering/quartermaster/internal/rex"
	"github.com/firefly-engineering/quartermaster/internal/tracker"
	"github.com/firefly-engineering/quartermaster/internal/vocab"
)

// refreshNote runs the worklog's refresh (docs/bosun.md, Commands), for a config with a pass that
// reads the records, which needs no journal. What the worklog's guards leave for
// later is no failure. Its failure is raised as an event and returned; success clears the event. A
// run that waits for its environment to be prepared raises its project's template event, and one whose publish is held for too long an event of its own. With every project
// switched off, nothing is refreshed, and the events of their runs still close. Every project of the
// identities of those held is left alone.
func (r *run) refreshNote(ctx context.Context, held map[string]bool) error {
	cfg, stdout, ev, changed := r.cfg, r.out, r.ev, r.changed
	skip := r.identitiesOf(held)
	if !hasPass(cfg) {
		if len(r.off) > 0 {
			r.settleTemplates(nil, skip)
			ev.SettlePrefix(events.PublishPrefix, events.PublishReleased)
		}
		return nil
	}
	wl, err := r.worklog()
	var done worklog.Refreshed
	if err == nil {
		done, err = wl.Refresh(ctx, skip)
	}
	if err != nil {
		ev.Raise(events.RefreshFailed(err))
		return fmt.Errorf("refresh: %w", err)
	}
	ev.Clear(events.Refresh, "")
	if done.Applied > 0 {
		changed()
		_, _ = fmt.Fprintf(stdout, "bosun: refreshed the note: %d change(s)\n", done.Applied)
	}
	for _, held := range done.Held {
		_, _ = fmt.Fprintf(stdout, "bosun: refresh: %s: publish held: %s\n", held.Item, held.Reason)
		if held.Overdue {
			ev.Raise(events.PublishHeld(held.Repo, held.Item, held.Why, held.Since))
		}
	}
	ev.SettlePrefix(events.PublishPrefix, events.PublishReleased)
	for _, kept := range done.KeptTabs {
		_, _ = fmt.Fprintf(stdout, "bosun: refresh: %s: tab kept since %s: %s\n", kept.Item, kept.Since.UTC().Format(time.RFC3339), kept.Reason)
	}
	for _, u := range done.Unanswered {
		_, _ = fmt.Fprintf(stdout, "bosun: refresh: machine %s does not answer, %d record(s) left as they were: %s\n", u.Machine, len(u.Items), u.Reason)
		ev.Raise(events.MachineUnanswered(u.Machine, u.Reason))
	}
	ev.SettleAll(events.MachineSilent)
	for _, w := range done.Warnings {
		_, _ = fmt.Fprintf(stdout, "bosun: refresh: %s\n", w)
	}
	// Raised before the dispatch pass, whose clear of the same project's then loses.
	for _, w := range done.Waits {
		u := vocab.Unprepared{Environment: w.Environment, Repo: w.Repo}
		if w.Machine != "" { // which alone tells it, as in a dispatch's refusal: the two are one wait
			u = vocab.Unprepared{Machine: w.Machine, Repo: w.Repo}
		}
		e := events.TemplateMissing(u, "^"+w.Item)
		e.Wait.First = events.FirstDo(w.Reason)
		ev.Raise(e)
	}
	r.settleTemplates(done.Started, skip)
	return nil
}

// settleTemplates closes open template events, once no run of the project may wait:
//
//   - of a project that the dispatch pass does not visit, a switched-off one included, unless an
//     owner's repos could not be listed, as that may hide a project that the pass visits;
//   - of one that it visits, when a run among started, those whose agent the refresh started, is in the
//     environment the event names, or the project's present one when it has one alone, or, for one that names a machine, on that one: what it waits for
//     is there, though a run that fills the cap keeps the pass from finding out. An event whose title, edited
//     maybe, does not say what it waits for stays. That pass closes the others, and its raise wins.
//
// It is called when the refresh succeeded, which raised the event of each run that waits, or when
// there was none to make. Of the projects of the identities skipped, which the refresh left alone, nothing was
// learned.
func (r *run) settleTemplates(started []worklog.Started, skipped []string) {
	r.ev.Settle(events.Template, func(open []worklog.Item, repo string) bool {
		if slices.Contains(skipped, r.identityName(repo)) || events.AwaitsRefresh(open, repo) {
			return false
		}
		p := r.cfg.Projects[repo]
		if p.Dispatch == nil {
			return !r.unlisted
		}
		waits, ok := events.WaitsFor(open, repo)
		if !ok {
			return false
		}
		return slices.ContainsFunc(started, func(s worklog.Started) bool {
			if waits.Machine != "" {
				return s.Repo == repo && s.Machine == waits.Machine
			}
			return s.Repo == repo && (s.Environment == waits.Environment || !p.EnvironmentPerRun && s.Environment == p.Environment)
		})
	})
}

// mergePass runs the auto-merge pass for the projects whose config has a policy. With none, it
// calls neither gh nor the worklog. A Linear workspace in the config gives it Linear access, to
// read the issue of a Linear-dispatched PR, as a Jira site gives it Jira's; a project with a private tracker gives it beadwork's, to
// read the task of a PR dispatched from one. The projects held are left alone.
func (r *run) mergePass(ctx context.Context, held map[string]bool) error {
	cfg, c, stdout, ev := r.cfg, r.clients, r.out, r.ev
	repos := r.unheld(passMerge, held)
	if len(repos) == 0 {
		return nil
	}
	if err := c.GitHubErr; err != nil {
		failAll(ev, "auto-merge", repos, err)
		return fmt.Errorf("auto-merge: %w", err)
	}
	wl, err := r.worklog()
	if err != nil {
		failAll(ev, "auto-merge", repos, err)
		return fmt.Errorf("auto-merge: %w", err)
	}
	p := automerge.Pass{
		GitHubFor: r.reviews(),
		Linear:    c.Linear,
		Jira:      c.Jira,
		Notes:     wl,
		Out:       stdout,
		Events:    ev,
		Held:      held,
		Backoff:   r.state.backoff,
		Changed:   r.changed,
	}
	if bw := beadwork(cfg, c.Beadwork); bw != nil {
		p.Beadwork = bw
	}
	return p.Run(ctx, cfg.Projects)
}

// reviews reads and merges each project's PRs under its identity.
func (r *run) reviews() automerge.ByProject {
	gh := r.gh(r.state.cache, r.identity)
	return func(repo string) *automerge.GitHub {
		_, run := gh(repo)
		return automerge.NewGitHub(run)
	}
}

// dispatchPass runs the dispatch pass for the projects whose config has a dispatch table, but for those held,
// and takes the switched-off ones that have one too. With neither, it calls neither gh, the worklog,
// Linear nor Jira. A GitHub project's issues need gh; with it missing the pass reports each such project and still serves the others.
func (r *run) dispatchPass(ctx context.Context, failing map[string][]string, held map[string]bool, q dispatch.Quota) error {
	cfg, c, ev := r.cfg, r.clients, r.ev
	off := projectsWith(r.off, func(p config.Project) bool { return p.Dispatch != nil })
	if len(off) == 0 && !slices.ContainsFunc(slices.Collect(maps.Values(cfg.Projects)), func(p config.Project) bool { return p.Dispatch != nil }) {
		return nil
	}
	wl, err := r.worklog()
	if err != nil {
		failAll(ev, "dispatch", r.unheld(passDispatch, held), err)
		return fmt.Errorf("dispatch: %w", err)
	}
	wl = wl.WithWarnings(func(item, line string) { _, _ = fmt.Fprintf(r.out, "dispatch: ^%s: %s\n", item, line) })
	p := dispatch.Pass{Notes: wl, Linear: c.Linear, Jira: c.Jira, Out: r.out, Events: ev, Backoff: r.state.backoff, Quota: q, Preflight: failing, Off: off, Held: held, Profile: r.profile, Changed: r.changed}
	if err := r.state.openDispatch(cfg); err != nil {
		return fmt.Errorf("dispatch: %w", err)
	}
	p.Stale, p.Breaker = r.state.stale, r.state.breaker
	if p.Stale != nil {
		p.Stale.Now = c.Now
	}
	// The rituals are checked first (ADR 0019): a due one holds back what its scope covers, and a
	// check that cannot run holds back everything.
	p.Rituals, p.RitualsErr = wl.Rituals(ctx)
	if c.GitHubErr == nil {
		p.GitHub, p.Reviews = tracker.NewGitHubAs(r.gh(r.state.cache, r.identity)), r.reviews()
	}
	// Without rex the unblock step leaves a running worker to the worklog's own guard.
	if c.Rex.Run != nil {
		p.Agents = rexAgents{c.Rex}
	}
	if bw := beadwork(cfg, c.Beadwork); bw != nil {
		p.Beadwork = bw
		p.Git = c.Git // `me` is git's user.name in the project's checkout
	}
	p.Ready = r.state.openReady(c.Now())
	return p.Run(ctx, cfg)
}

// beadwork is the private trackers of the projects of cfg that have one, each synced around its
// reads and writes (ADR 0017); nil when none has. bw runs in the project's main checkout, <projects.root>/<owner>/<repo>.
func beadwork(cfg config.Config, bw tracker.BeadworkRunner) *tracker.SyncedBeadwork {
	dirs := map[string]string{}
	for repo, pr := range cfg.Projects {
		if pr.Private != nil {
			dirs[repo] = cfg.Checkout(repo)
		}
	}
	if len(dirs) == 0 {
		return nil
	}
	return tracker.NewSyncedBeadwork(tracker.NewBeadwork(bw, private.Checkouts(dirs)))
}

// rexAgents reads the status of rex's agents, by pane.
type rexAgents struct{ c rex.Client }

func (r rexAgents) Statuses(ctx context.Context) (map[string]string, error) {
	as, err := r.c.AgentList(ctx)
	if err != nil {
		return nil, err
	}
	m := make(map[string]string, len(as))
	for _, a := range as {
		m[a.Pane] = a.Status
	}
	return m, nil
}
