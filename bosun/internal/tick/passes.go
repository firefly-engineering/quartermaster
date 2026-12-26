package tick

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/firefly-engineering/quartermaster/bosun/internal/automerge"
	"github.com/firefly-engineering/quartermaster/bosun/internal/config"
	"github.com/firefly-engineering/quartermaster/bosun/internal/dispatch"
	"github.com/firefly-engineering/quartermaster/bosun/internal/events"
	"github.com/firefly-engineering/quartermaster/bosun/internal/worklog"
	"github.com/firefly-engineering/quartermaster/internal/command"
	"github.com/firefly-engineering/quartermaster/internal/private"
	"github.com/firefly-engineering/quartermaster/internal/rex"
	"github.com/firefly-engineering/quartermaster/internal/tracker"
)

// refreshNote runs the worklog's refresh (docs/bosun.md, Commands), for a config with a pass that
// reads the records, which needs no journal. What the worklog's guards leave for
// later is no failure. Its failure is raised as an event and returned; success clears the event.
func (r *run) refreshNote(ctx context.Context) error {
	cfg, stdout, ev, changed := r.cfg, r.out, r.ev, r.changed
	if !hasPass(cfg) {
		return nil
	}
	wl, err := r.worklog()
	var done worklog.Refreshed
	if err == nil {
		done, err = wl.Refresh(ctx)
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
	}
	for _, kept := range done.KeptTabs {
		_, _ = fmt.Fprintf(stdout, "bosun: refresh: %s: tab kept since %s: %s\n", kept.Item, kept.Since.UTC().Format(time.RFC3339), kept.Reason)
	}
	for _, w := range done.Warnings {
		_, _ = fmt.Fprintf(stdout, "bosun: refresh: %s\n", w)
	}
	return nil
}

// mergePass runs the auto-merge pass for the projects whose config has a policy. With none, it
// looks up neither gh nor the worklog. A Linear workspace in cfg gives it Linear access, to read
// the issue of a Linear-dispatched PR; a project with a private tracker gives it beadwork's, to
// read the task of a PR dispatched from one.
func (r *run) mergePass(ctx context.Context) error {
	cfg, h, stdout, ev := r.cfg, r.host, r.out, r.ev
	if !slices.ContainsFunc(slices.Collect(maps.Values(cfg.Projects)), func(p config.Project) bool { return p.AutoMerge != nil }) {
		return nil
	}
	repos := projectsWith(cfg, func(p config.Project) bool { return p.AutoMerge != nil })
	gh, err := h.LookPath("gh")
	if err != nil {
		failAll(ev, "auto-merge", repos, err)
		return fmt.Errorf("auto-merge: %w", err)
	}
	wl, err := r.worklog()
	if err != nil {
		failAll(ev, "auto-merge", repos, err)
		return fmt.Errorf("auto-merge: %w", err)
	}
	p := automerge.Pass{
		GitHub:  automerge.NewGitHub(r.state.cache.Wrap(runner(gh, h.Environ))),
		Notes:   wl,
		Out:     stdout,
		Events:  ev,
		Backoff: r.state.backoff,
		Changed: r.changed,
	}
	if len(cfg.Linear) > 0 {
		p.Linear = tracker.NewLinear(&http.Client{Timeout: time.Minute}, h.Linear, linearKeys(cfg, h))
	}
	if bw := beadwork(cfg, h); bw != nil {
		p.Beadwork = bw
	}
	return p.Run(ctx, cfg.Projects)
}

// dispatchPass runs the dispatch pass for the projects whose config has a dispatch table; off is
// those that have one and are switched off. With neither, it looks up neither gh, the worklog nor
// Linear. A GitHub project's issues need gh on PATH; with it missing the pass reports each such project and still serves the Linear ones.
func (r *run) dispatchPass(ctx context.Context, failing map[string][]string, off []string, q dispatch.Quota) error {
	cfg, h, ev := r.cfg, r.host, r.ev
	if len(off) == 0 && !slices.ContainsFunc(slices.Collect(maps.Values(cfg.Projects)), func(p config.Project) bool { return p.Dispatch != nil }) {
		return nil
	}
	wl, err := r.worklog()
	if err != nil {
		failAll(ev, "dispatch", projectsWith(cfg, func(p config.Project) bool { return p.Dispatch != nil }), err)
		return fmt.Errorf("dispatch: %w", err)
	}
	p := dispatch.Pass{Notes: wl, Out: r.out, Events: ev, Backoff: r.state.backoff, Quota: q, Preflight: failing, Off: off, Changed: r.changed}
	if err := r.state.openDispatch(cfg); err != nil {
		return fmt.Errorf("dispatch: %w", err)
	}
	p.Stale, p.Breaker = r.state.stale, r.state.breaker
	if p.Stale != nil {
		p.Stale.Now = h.now
	}
	// The rituals are checked first (ADR 0019): a due one holds back what its scope covers, and a
	// check that cannot run holds back everything.
	p.Rituals, p.RitualsErr = wl.Rituals(ctx)
	if gh, err := h.LookPath("gh"); err == nil {
		p.GitHub = tracker.NewGitHub(r.state.cache.Wrap(runner(gh, h.Environ)))
		p.Reviews = automerge.NewGitHub(r.state.cache.Wrap(runner(gh, h.Environ)))
	}
	// Without rex the unblock step leaves a running worker to the worklog's own guard.
	if path, err := h.LookPath("rex"); err == nil {
		p.Agents = rexAgents{rex.New(path, h.Environ)}
	}
	if len(cfg.Linear) > 0 {
		p.Linear = tracker.NewLinear(&http.Client{Timeout: time.Minute}, h.Linear, linearKeys(cfg, h))
	}
	if bw := beadwork(cfg, h); bw != nil {
		p.Beadwork = bw
		p.Git = private.GitRunner(h.path("git"), h.Environ) // `me` is git's user.name in the project's checkout
	}
	p.Ready = r.state.openReady(h.now())
	return p.Run(ctx, cfg)
}

// beadwork is the private trackers of the projects of cfg that have one, each synced around its
// reads and writes (ADR 0017); nil when none has. bw runs in the project's main checkout, <projects.root>/<owner>/<repo>, and is looked up only when a call needs it.
func beadwork(cfg config.Config, h Host) *tracker.SyncedBeadwork {
	dirs := map[string]string{}
	for repo, pr := range cfg.Projects {
		if pr.Private != nil {
			dirs[repo] = cfg.Checkout(repo)
		}
	}
	if len(dirs) == 0 {
		return nil
	}
	return tracker.NewSyncedBeadwork(tracker.NewBeadwork(private.BeadworkRunner(h.path("bw"), h.Environ), private.Checkouts(dirs)))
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

// linearKeys are the API keys of the Linear workspaces in cfg: each runs its workspace's
// api_key_command at most once, when a Linear call first needs the key, as the worklog's does.
// A failing command's error carries its standard error only, as its standard output may hold a
// key.
func linearKeys(cfg config.Config, h Host) map[string]tracker.Key {
	keys := make(map[string]tracker.Key, len(cfg.Linear))
	for ws, l := range cfg.Linear {
		argv := l.APIKeyCommand
		keys[ws] = tracker.OnceKey(func(ctx context.Context) ([]byte, error) {
			path, err := h.LookPath(argv[0])
			if err != nil {
				return nil, fmt.Errorf("linear.%s.api_key_command: %w", ws, err)
			}
			out, err := command.Run(ctx, path, "", h.Environ, argv[1:])
			if exit := (*command.ExitError)(nil); errors.As(err, &exit) {
				return nil, fmt.Errorf("linear.%s.api_key_command %s exited non-zero: %s", ws, argv[0],
					strings.TrimSpace(string(exit.Stderr)))
			}
			if err != nil {
				return nil, fmt.Errorf("linear.%s.api_key_command: %w", ws, err)
			}
			return out, nil
		})
	}
	return keys
}
