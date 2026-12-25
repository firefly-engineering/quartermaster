// Package tick is what one full `bosun tick` runs below main (docs/bosun.md): it produces the
// effective project set ([Projects]), holds the state directory and one worklog client, and
// hands them finished to the passes, in the order of ADR 0015.
//
// The package reads neither the environment nor the cwd: main passes them in a [Host], with the
// state directory's path.
package tick

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/firefly-engineering/quartermaster/bosun/internal/config"
	"github.com/firefly-engineering/quartermaster/bosun/internal/events"
	"github.com/firefly-engineering/quartermaster/bosun/internal/pass"
	"github.com/firefly-engineering/quartermaster/bosun/internal/worklog"
	"github.com/firefly-engineering/quartermaster/internal/command"
	"github.com/firefly-engineering/quartermaster/internal/private"
	"github.com/firefly-engineering/quartermaster/internal/quota"
	"github.com/firefly-engineering/quartermaster/internal/tracker"
)

// Host is what main reads from the process.
type Host struct {
	Getenv   func(string) string
	Home     string                       // "" when unknown
	Environ  []string                     // the whole environment, which gh and the worklog run with
	LookPath func(string) (string, error) // finds an executable on PATH
	Linear   string                       // Linear's GraphQL endpoint
	Usage    string                       // Claude's usage endpoint
	IsDir    func(string) bool            // whether a directory exists, for the checkouts of a wildcard's repos
	Now      func() time.Time             // the clock; nil is time.Now
}

// now is the current time from h.Now, or time.Now when h.Now is nil.
func (h Host) now() time.Time {
	if h.Now != nil {
		return h.Now()
	}
	return time.Now()
}

// path is the executable name found on PATH, "" when it is not.
func (h Host) path(name string) string {
	p, _ := h.LookPath(name)
	return p
}

// Tick is one tick over a loaded config.
type Tick struct {
	cfg  config.Config
	host Host
	dir  string // bosun's state directory; "" when it cannot be placed
	// worklog is the tick's one client of the worklog's CLI, looked up when first needed: a config
	// with no pass looks up none.
	worklog func() (*worklog.Client, error)
}

// New is the tick of cfg, with its state in dir.
func New(cfg config.Config, h Host, dir string) *Tick {
	return &Tick{cfg: cfg, host: h, dir: dir, worklog: sync.OnceValues(func() (*worklog.Client, error) { return worklogClient(cfg, h) })}
}

// worklogClient is the client of the worklog's CLI that cfg names: [worklog] command, an absolute
// path or a name looked up on PATH, and its --config.
func worklogClient(cfg config.Config, h Host) (*worklog.Client, error) {
	name := cfg.Worklog.Command
	if name == "" {
		name = config.WorklogCommand
	}
	path := name
	if !filepath.IsAbs(path) {
		var err error
		if path, err = h.LookPath(name); err != nil {
			return nil, fmt.Errorf("worklog: %w", err)
		}
	}
	return worklog.New(runner(path, h.Environ), cfg.Worklog.Config), nil
}

// runner runs the executable at path with env, as gh's and the worklog's callers want: standard
// output back, and what the command wrote on standard error in the error.
func runner(path string, env []string) func(context.Context, ...string) ([]byte, error) {
	return func(ctx context.Context, args ...string) ([]byte, error) {
		out, err := command.Run(ctx, path, "", env, args)
		if exit := (*command.ExitError)(nil); errors.As(err, &exit) {
			return nil, errors.New(exit.Message())
		}
		return out, err
	}
}

// Reports are the hashes of the reports no record has applied, by record id. A worklog that
// cannot say has none: the next tick due by the clock runs its refresh, which reports why.
func (t *Tick) Reports(ctx context.Context) map[string]string {
	wl, err := t.worklog()
	if err != nil {
		return nil
	}
	reports, err := wl.Reports(ctx)
	if err != nil {
		return nil
	}
	return reports
}

// sources are what [Projects] asks on this host.
func (t *Tick) sources() Sources {
	h := t.host
	has := h.IsDir
	if has == nil {
		has = func(string) bool { return false }
	}
	return Sources{
		// gh is looked up at the listing: a config with no wildcard needs none.
		Repos: tracker.NewGitHub(func(ctx context.Context, args ...string) ([]byte, error) {
			gh, err := h.LookPath("gh")
			if err != nil {
				return nil, err
			}
			return runner(gh, h.Environ)(ctx, args...)
		}),
		HasCheckout: has,
		Git: func() private.Git {
			return private.GitRunner(h.path("git"), h.Environ)
		},
		Worklog: func() (ProjectReader, error) {
			wl, err := t.worklog()
			if err != nil {
				return nil, err
			}
			return wl, nil
		},
	}
}

// run is one tick under the pass lock: what the passes are handed.
type run struct {
	*Tick
	cfg     config.Config // the effective one, once Projects has made it
	out     io.Writer
	ev      events.Sink
	state   *state
	changed func() // told of what keeps bosun active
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
	if t.cfg.Pace != nil {
		woke, werr := st.openPace()
		if werr != nil {
			return werr
		}
		changed = woke
		_, _, hold := t.cfg.Pace.Durations()
		active = woke || st.pace.IsActive(t.host.now(), hold)
		st.pace.Reports = t.Reports(ctx)
		defer func() {
			err = errors.Join(err, st.savePace(t.host.now(), low, changed))
		}()
	}
	rec := events.New(out)
	r := &run{Tick: t, out: out, ev: rec, state: st, changed: func() { changed = true }}
	// The projects are made once, under the lock, before any pass: every pass then reads the same
	// ones.
	set, err := Projects(ctx, t.cfg, t.sources(), out, rec)
	if err != nil {
		return errors.Join(err, t.flushEvents(ctx, rec))
	}
	r.cfg = set.Config
	// The merge pass runs first, then the dispatch (ADR 0015). One failing does not stop the
	// other: each is a pass over what the developer opted into. The dispatch pass unblocks before
	// it picks.
	// What the passes met that needs the developer is written into the note once, after both: a
	// failed write goes to the output and fails the tick no earlier than the passes would.
	// The backoff state (docs/bosun.md, "Backoff") is read once and written once, under the lock.
	if err := st.openBackoff(r.cfg); err != nil {
		return errors.Join(set.Unlisted, err, t.flushEvents(ctx, rec))
	}
	// The note is refreshed before the passes (step 0, ADR 0015): merged work is DONE, finished
	// tabs are closed and their slots free when the dispatch pass counts them. A failure is an event
	// and the passes run on the note as it is.
	// A pass whose GitHub rate-limit budget is low is held, the refresh too, since it reads
	// GitHub; the others still run.
	held := r.holdForBudget(ctx)
	low = len(held) > 0
	st.backoff.Active = active && !low
	// What the sandboxed harnesses lack is checked once, before any pass (docs/bosun.md,
	// "Preflight"): the dispatch pass holds the work that would resolve to a failing one.
	failing, preflightErr := r.preflight(ctx)
	qm := newQuotaLog(func() quota.Meter { return quotaMeter(r.cfg, t.host) })
	refreshErr := skippable(held, "refresh", func() error { return r.refreshNote(ctx) })
	err = errors.Join(set.Unlisted, preflightErr, refreshErr,
		skippable(held, "auto-merge", func() error { return r.mergePass(ctx) }),
		skippable(held, "dispatch", func() error { return r.dispatchPass(ctx, failing, set.Off, qm) }))
	changed = changed || st.backoff.Changed()
	err = errors.Join(err, st.save(out), t.flushEvents(ctx, rec))
	// The pulse comes last, so it counts what this tick wrote.
	err = errors.Join(err, r.pulseStep(ctx, qm))
	return errors.Join(err, qm.write(out))
}

// projectsWith is the repos of the projects of cfg for which keep holds, sorted.
func projectsWith(cfg config.Config, keep func(config.Project) bool) []string {
	var repos []string
	for repo, p := range cfg.Projects {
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
