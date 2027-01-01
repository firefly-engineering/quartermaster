// Package tick is what one full `bosun tick` runs below main (docs/bosun.md): [Projects] makes the
// effective project set (wildcards, private checks, `Projects.md`, the worklog's resolution, in
// that order), one state type opens and saves the state directory's stores (nil is off), and the
// passes are run with them and one worklog client, in the order of ADR 0015. The refresh's runs that
// wait for their environment raise their project's template event there (passes.go). Before any of it the tokens
// of the runs on other machines are renewed, and again while the tick runs (renew.go). After the passes, what runs start from is prepared and pruned, in processes
// that outlive the tick (images.go). [Tick.Due] decides whether
// a firing runs a full tick.
//
// The package reads neither the environment nor the cwd, and finds no program: main resolves them
// and hands the tick ready [Clients], with the state directory's path. Its tests are in process
// (fakes_test.go), the steps' order included.
package tick

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"slices"
	"time"

	"github.com/firefly-engineering/quartermaster/bosun/internal/config"
	"github.com/firefly-engineering/quartermaster/bosun/internal/events"
	"github.com/firefly-engineering/quartermaster/bosun/internal/pass"
	"github.com/firefly-engineering/quartermaster/bosun/internal/worklog"
	"github.com/firefly-engineering/quartermaster/internal/ghcache"
	"github.com/firefly-engineering/quartermaster/internal/identity"
	"github.com/firefly-engineering/quartermaster/internal/private"
	"github.com/firefly-engineering/quartermaster/internal/quota"
	"github.com/firefly-engineering/quartermaster/internal/rex"
	"github.com/firefly-engineering/quartermaster/internal/tracker"
)

// Clients are the host's programs and services, which main makes ready once a process. The tick
// looks nothing up: a program main did not find is said by its Err field for gh and the worklog,
// by each run for git and bw, by the zero Client for rex and by a nil Meter.Agy for agy.
type Clients struct {
	// GitHub runs gh, uncached: the ETag cache is in the state directory, so the tick puts it in
	// front under the pass lock. GitHubErr is why there is no gh. GitHubAs is GitHub under an identity
	// that is not the default one, its errors naming it.
	GitHub    tracker.Runner
	GitHubAs  func(identity.Identity) tracker.Runner
	GitHubErr error
	// Worklog is the one client of the worklog's CLI. WorklogErr is why there is none.
	Worklog    *worklog.Client
	WorklogErr error
	Git        private.Git            // reports a git that was not found at each run
	Beadwork   tracker.BeadworkRunner // runs bw, as Git; the tick knows which checkouts have a private tracker
	Linear     tracker.Tracker        // nil when the config has no Linear workspace
	Jira       tracker.Tracker        // nil when the config has no Jira site
	Rex        rex.Client             // the zero Client when rex was not found
	Meter      quota.Meter            // reads the accounts' usage
	IsDir      func(string) bool      // whether a directory exists, for the checkouts of a wildcard's repos
	Now        func() time.Time       // the clock
}

// Tick is one tick over a loaded config.
type Tick struct {
	cfg     config.Config
	clients Clients
	dir     string // bosun's state directory; "" when it cannot be placed
}

// New is the tick of cfg over the clients c, with its state in dir.
func New(cfg config.Config, c Clients, dir string) *Tick {
	return &Tick{cfg: cfg, clients: c, dir: dir}
}

// worklog is the tick's client of the worklog's CLI, or why there is none.
func (t *Tick) worklog() (*worklog.Client, error) { return t.clients.Worklog, t.clients.WorklogErr }

// sources are what [Projects] asks on this host.
func (t *Tick) sources() Sources {
	return Sources{
		Repos: func(as identityOf) tracker.RepoLister {
			if err := t.clients.GitHubErr; err != nil {
				return unlistable{fmt.Errorf("gh: %w", err)}
			}
			return tracker.NewGitHubAs(t.gh(nil, as))
		},
		HasCheckout: t.clients.IsDir,
		Git:         t.clients.Git,
		Worklog: func() (ProjectReader, error) {
			wl, err := t.worklog()
			if err != nil {
				return nil, err
			}
			return wl, nil
		},
	}
}

// gh gives how gh runs for a project, and the name of the identity it runs under, each identity's reads
// kept in cache apart; a nil cache keeps none.
func (t *Tick) gh(cache *ghcache.Cache, as identityOf) func(project string) (string, tracker.Runner) {
	return func(project string) (string, tracker.Runner) {
		var who identity.Identity
		if as != nil {
			who = as(project)
		}
		if who.Default() {
			return "", cache.Wrap(t.clients.GitHub)
		}
		return who.Name, cache.WrapAs(who.GHConfigDir, t.clients.GitHubAs(who))
	}
}

// run is one tick under the pass lock: what the passes are handed.
type run struct {
	*Tick
	cfg   config.Config // the effective one, once Projects has made it
	out   io.Writer
	ev    *events.Recorder
	state *state
	// unlisted says that an owner's repos could not be listed, so cfg may lack some.
	unlisted bool
	profile  worklog.Profile           // what the developer chose to have worked on
	identity identityOf                // whom a project is read as
	off      map[string]config.Project // the projects switched off (Set.Off)
	declared []string                  // the projects of the worklog's config (Set.Declared)
	changed  func()                    // told of what keeps bosun active
	renewed  func() error              // ends the renewals that startRenewing started, for finish
}

// Run runs the passes, under the pass lock, saying what they did on out. A tick that finds
// another pass running says so and does nothing.
func (t *Tick) Run(ctx context.Context, out io.Writer) (err error) {
	if t.dir == "" {
		return errors.New("no home directory: cannot place the state directory")
	}
	release, err := pass.Lock(filepath.Join(t.dir, "pass.lock"))
	if errors.Is(err, pass.ErrBusy) {
		_, err = fmt.Fprintln(out, "bosun: another pass is running; nothing to do")
		return err
	}
	if err != nil {
		return err
	}
	defer release()
	st := openState(t.dir)
	// What the tick sees or makes change keeps bosun active. With a [pace] table the state is
	// read and written under the lock, and the wake is served: one written from here on is the
	// next firing's.
	var changed, low, active bool
	rec := events.New(out)
	r := &run{Tick: t, out: out, ev: rec, state: st, changed: func() { changed = true }}
	if t.cfg.Pace != nil {
		woke, werr := st.openPace()
		if werr != nil {
			r.startRenewing(ctx)
			return errors.Join(werr, r.finish(ctx))
		}
		changed = woke
		_, _, hold := t.cfg.Pace.Durations()
		active = woke || st.pace.IsActive(t.clients.Now(), hold)
		st.pace.Reports = t.reports(ctx)
		defer func() {
			err = errors.Join(err, st.savePace(t.clients.Now(), low, changed))
		}()
	}
	// Before anything that fails or holds the tick.
	r.startRenewing(ctx)
	// The projects are made once, under the lock, before any pass: every pass then reads the same
	// ones.
	set, err := Projects(ctx, t.cfg, t.sources(), out, rec)
	if err != nil {
		return errors.Join(err, r.finish(ctx))
	}
	r.cfg, r.unlisted, r.profile, r.identity = set.Config, set.Unlisted != nil, set.Profile, set.Identity
	r.off, r.declared = set.Off, set.Declared
	r.checkGap()
	// The merge pass runs first, then the dispatch (ADR 0015). One failing does not stop the
	// other: each is a pass over what the developer opted into. The dispatch pass unblocks before
	// it picks.
	// What the passes met that needs the developer is written into the note once, after both: a
	// failed write goes to the output and fails the tick no earlier than the passes would.
	// The backoff state (docs/bosun.md, "Backoff") is read once and written once, under the lock.
	if err := st.openBackoff(r.cfg); err != nil {
		return errors.Join(set.Unlisted, err, r.finish(ctx))
	}
	// The note is refreshed before the passes (step 0, ADR 0015): merged work is DONE, finished
	// tabs are closed and their slots free when the dispatch pass counts them. A failure is an event
	// and the passes run on the note as it is.
	// A pass is held for the projects of a GitHub identity whose rate-limit budget is low, the refresh
	// too, since it reads GitHub; those of the others go on.
	h, allLow := r.holdForBudget(ctx)
	low = allLow
	st.backoff.Active = active && !low
	// What the sandboxed harnesses lack is checked once, before any pass (docs/bosun.md,
	// "Preflight"): the dispatch pass holds the runs that would resolve to a failing one.
	failing, preflightErr := r.preflight(ctx)
	qm := newQuotaLog(t.clients.Meter)
	refreshErr := r.refreshNote(ctx, h[passRefresh]) // it covers every record, so no hold is all it has
	err = errors.Join(set.Unlisted, preflightErr, refreshErr,
		r.unlessHeld(h, passMerge, func(held map[string]bool) error { return r.mergePass(ctx, held) }),
		r.unlessHeld(h, passDispatch, func(held map[string]bool) error { return r.dispatchPass(ctx, failing, held, qm) }))
	err = errors.Join(err, r.tendImages(ctx)) // after both: it takes what they met that waits
	changed = changed || st.backoff.Changed()
	err = errors.Join(err, st.save(out), r.finish(ctx))
	// The pulse comes last, so it counts what this tick wrote.
	err = errors.Join(err, r.pulseStep(ctx, qm))
	return errors.Join(err, qm.write(out))
}

// projectsWith is the repos of projects for which keep holds, sorted.
func projectsWith(projects map[string]config.Project, keep func(config.Project) bool) []string {
	var repos []string
	for repo, p := range projects {
		if keep(p) {
			repos = append(repos, repo)
		}
	}
	slices.Sort(repos)
	return repos
}

// failAll reports that the pass of every project of repos failed with err, for a failure before
// any project is looked at.
func failAll(ev events.Sink, pass string, repos []string, err error) {
	for _, repo := range repos {
		ev.Raise(events.PassFailed(pass, repo, err))
	}
}
