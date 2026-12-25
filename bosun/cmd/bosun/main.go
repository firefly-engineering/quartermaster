// Command bosun feeds agents and merges on a timer, one pass at a time (docs/bosun.md). It is
// the second tool of the quartermaster suite (ADR 0009, ADR 0015).
//
// main is the one place that reads the process's environment and home; it resolves the config
// and state paths and passes them down.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/firefly-engineering/quartermaster/bosun/internal/automerge"
	"github.com/firefly-engineering/quartermaster/bosun/internal/backoff"
	"github.com/firefly-engineering/quartermaster/bosun/internal/breaker"
	"github.com/firefly-engineering/quartermaster/bosun/internal/config"
	"github.com/firefly-engineering/quartermaster/bosun/internal/dispatch"
	"github.com/firefly-engineering/quartermaster/bosun/internal/events"
	"github.com/firefly-engineering/quartermaster/bosun/internal/pace"
	"github.com/firefly-engineering/quartermaster/bosun/internal/pass"
	"github.com/firefly-engineering/quartermaster/bosun/internal/readystate"
	"github.com/firefly-engineering/quartermaster/bosun/internal/stale"
	"github.com/firefly-engineering/quartermaster/bosun/internal/worklog"
	"github.com/firefly-engineering/quartermaster/internal/command"
	"github.com/firefly-engineering/quartermaster/internal/ghcache"
	"github.com/firefly-engineering/quartermaster/internal/private"
	"github.com/firefly-engineering/quartermaster/internal/quota"
	"github.com/firefly-engineering/quartermaster/internal/rex"
	"github.com/firefly-engineering/quartermaster/internal/tracker"
)

var version = "dev"

// host is what main reads from the process, gathered once so tests can stand in for it.
type host struct {
	getenv   func(string) string
	home     string                       // "" when unknown
	environ  []string                     // the whole environment, which gh and the worklog run with
	lookPath func(string) (string, error) // finds an executable on PATH
	linear   string                       // Linear's GraphQL endpoint
	usage    string                       // Claude's usage endpoint
	isDir    func(string) bool            // whether a directory exists, for the checkouts of a wildcard's repos
	now      func() time.Time             // the clock; nil is time.Now
	// ghCache is the ETag cache of gh's REST reads, in the state directory: runTick opens it.
	// Nil caches nothing.
	ghCache *ghcache.Cache
}

func osHost() host {
	home, _ := os.UserHomeDir()
	return host{getenv: os.Getenv, home: home, environ: os.Environ(), lookPath: exec.LookPath, linear: tracker.LinearEndpoint, usage: quota.UsageEndpoint, isDir: isDir, now: time.Now}
}

func isDir(p string) bool {
	fi, err := os.Stat(p)
	return err == nil && fi.IsDir()
}

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr, osHost()))
}

func usage(stderr io.Writer) int {
	_, _ = fmt.Fprintln(stderr, "usage: bosun version\n"+
		"       bosun tick [--config <file>]\n"+
		"       bosun config check [--config <file>]")
	return 2
}

func run(args []string, stdout, stderr io.Writer, h host) int {
	if len(args) == 0 {
		return usage(stderr)
	}
	switch args[0] {
	case "version":
		if len(args) != 1 {
			return usage(stderr)
		}
		if _, err := fmt.Fprintln(stdout, version); err != nil {
			return 1
		}
		return 0
	case "tick":
		return tick(args[1:], stdout, stderr, h)
	case "config":
		return configVerb(args[1:], stderr, h)
	}
	return usage(stderr)
}

// defaultConfigPath is the user file's default path: $XDG_CONFIG_HOME, else ~/.config, joined
// with quartermaster/bosun.toml. A relative XDG_CONFIG_HOME is ignored, as the XDG spec
// requires. It returns "" when neither base is known.
func defaultConfigPath(getenv func(string) string, home string) string {
	base := getenv("XDG_CONFIG_HOME")
	if !filepath.IsAbs(base) {
		if home == "" {
			return ""
		}
		base = filepath.Join(home, ".config")
	}
	return filepath.Join(base, "quartermaster", "bosun.toml")
}

// stateDir is bosun's state directory, ~/.local/share/quartermaster/bosun. It returns "" when
// the home is unknown.
func stateDir(home string) string {
	if home == "" {
		return ""
	}
	return filepath.Join(home, ".local", "share", "quartermaster", "bosun")
}

// nowTime is the current time from h.now, or time.Now when h.now is nil.
func (h host) nowTime() time.Time {
	if h.now != nil {
		return h.now()
	}
	return time.Now()
}

// loadConfig loads bosun.toml from cfgFile, or the default path when empty, with h's home.
func loadConfig(cfgFile string, h host) (config.Config, error) {
	if cfgFile != "" && !filepath.IsAbs(cfgFile) {
		return config.Config{}, fmt.Errorf("--config %q is not an absolute path", cfgFile)
	}
	return config.Load(config.Options{Home: h.home, DefaultPath: defaultConfigPath(h.getenv, h.home), Config: cfgFile})
}

// configVerb is `bosun config check [--config <file>]`: it loads the configuration as tick does,
// prints nothing and exits 0 when it loads, and prints the loader's error and exits 1 otherwise.
// It touches no state directory, worklog, checkout or network.
func configVerb(args []string, stderr io.Writer, h host) int {
	if len(args) == 0 || args[0] != "check" {
		return usage(stderr)
	}
	fs := flag.NewFlagSet("config check", flag.ContinueOnError)
	fs.SetOutput(stderr)
	cfgFile := fs.String("config", "", "the config file, instead of the default one")
	if err := fs.Parse(args[1:]); err != nil {
		return 2 // the flag package has said why
	}
	if fs.NArg() != 0 {
		return usage(stderr)
	}
	if _, err := loadConfig(*cfgFile, h); err != nil {
		_, _ = fmt.Fprintln(stderr, "bosun config check:", err)
		return 1
	}
	return 0
}

// tick runs one pass. With a [pace] table it first probes whether one is due (probe), and
// exits 0 having printed nothing when not. It takes the pass lock first: a pass that finds
// another running says so and exits 0, since the timer will fire again. Every tick writes a tick-start line first and a
// tick-end line last on stdout, on every path out (docs/bosun.md).
func tick(args []string, stdout, stderr io.Writer, h host) int {
	fs := flag.NewFlagSet("tick", flag.ContinueOnError)
	fs.SetOutput(stderr)
	cfgFile := fs.String("config", "", "the config file, instead of the default one")
	if err := fs.Parse(args); err != nil {
		return 2 // the flag package has said why
	}
	if fs.NArg() != 0 {
		return usage(stderr)
	}
	start := h.nowTime()
	cfg, err := loadConfig(*cfgFile, h)
	why := ""
	if dir := stateDir(h.home); err == nil && cfg.Pace != nil && dir != "" {
		reason := probe(context.Background(), cfg, h, dir, start)
		if reason == "" {
			return 0
		}
		why = " reason=" + reason
	}
	_, _ = fmt.Fprintf(stdout, "tick-start %s pid=%d%s\n", start.UTC().Format(time.RFC3339), os.Getpid(), why)
	code := 0
	if err == nil {
		err = runTick(cfg, stdout, h)
	}
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "bosun tick:", err)
		code = 1
	}
	end := h.nowTime()
	_, _ = fmt.Fprintf(stdout, "tick-end %s duration=%s exit=%d\n", end.UTC().Format(time.RFC3339), end.Sub(start).Round(time.Millisecond), code)
	return code
}

// probe is why a full tick is due at now, or "" when none is (docs/bosun.md, "Pace"). It
// reads local state only: bosun's state directory and, through `worklog reports`, the records
// and the runs' directories. It takes no lock.
func probe(ctx context.Context, cfg config.Config, h host, dir string, now time.Time) string {
	if pace.Pending(filepath.Join(dir, pace.WakeFile)) {
		return pace.Wake
	}
	st := pace.Load(filepath.Join(dir, pace.File))
	for id, hash := range pendingReports(ctx, cfg, h) {
		if st.Reports[id] != hash {
			return pace.Report
		}
	}
	active, idle, hold := cfg.Pace.Durations()
	return st.Due(now, active, idle, hold)
}

// pendingReports are the hashes of the reports no record has applied, by record id. A worklog
// that cannot say has none: the next tick due by the clock runs its refresh, which reports why.
func pendingReports(ctx context.Context, cfg config.Config, h host) map[string]string {
	wl, err := worklogClient(cfg, h)
	if err != nil {
		return nil
	}
	reports, err := wl.Reports(ctx)
	if err != nil {
		return nil
	}
	return reports
}

func runTick(cfg config.Config, stdout io.Writer, h host) (err error) {
	dir := stateDir(h.home)
	if dir == "" {
		return errors.New("no home directory: cannot place the state directory")
	}
	release, err := pass.Lock(filepath.Join(dir, "pass.lock"))
	if errors.Is(err, pass.ErrBusy) {
		_, err = fmt.Fprintln(stdout, "bosun: another pass is running; nothing to do")
		return err
	}
	if err != nil {
		return err
	}
	defer release()
	ctx := context.Background()
	// What the tick sees or makes change keeps bosun active. With a [pace] table the state is
	// read and written under the lock, and the wake is served: one written from here on is the
	// next firing's.
	var changed, low, active bool
	mark := func() { changed = true }
	if cfg.Pace != nil {
		path := filepath.Join(dir, pace.File)
		st := pace.Load(path)
		st.Low = false
		woke, werr := pace.Take(filepath.Join(dir, pace.WakeFile))
		if werr != nil {
			return werr
		}
		changed = woke
		_, _, hold := cfg.Pace.Durations()
		active = woke || st.IsActive(h.nowTime(), hold)
		st.Reports = pendingReports(ctx, cfg, h)
		defer func() {
			st.Ended = h.nowTime()
			st.Low = low
			if changed {
				st.Changed = st.Ended
			}
			err = errors.Join(err, st.Save(path))
		}()
	}
	h.ghCache = ghcache.Open(dir, ghcache.DefaultMaxAge, nil)
	rec := events.New(stdout)
	// The wildcards are listed once, under the lock, before any pass: every pass then reads the
	// same projects. A failed listing is that owner's failure, the others still run.
	cfg, expErr := expandProjects(ctx, cfg, h, stdout, rec)
	if err := verifyPrivate(ctx, &cfg, h, stdout); err != nil {
		return errors.Join(expErr, err, flushEvents(ctx, cfg, h, rec))
	}
	// The merge pass runs first, then the dispatch (ADR 0015). One failing does not stop the
	// other: each is a pass over what the developer opted into. The dispatch pass unblocks before
	// it picks.
	// What the passes met that needs the developer is written into the note once, after both: a
	// failed write goes to the output and fails the tick no earlier than the passes would.
	// A project the developer switched off in Projects.md is left out of every pass, the refresh
	// excepted (it reconciles records, whatever their project).
	all := cfg
	if cfg, err = withoutInactive(ctx, cfg, stdout, h); err != nil {
		err = fmt.Errorf("projects: %w", err)
		failAll(rec, "auto-merge", projectsWith(all, func(p config.Project) bool { return p.AutoMerge != nil }), err)
		failAll(rec, "dispatch", projectsWith(all, func(p config.Project) bool { return p.Dispatch != nil }), err)
		return errors.Join(expErr, err, flushEvents(ctx, all, h, rec))
	}
	off := slices.DeleteFunc(projectsWith(all, func(p config.Project) bool { return p.Dispatch != nil }),
		func(repo string) bool { _, on := cfg.Projects[repo]; return on })
	// The worklog's config declares each project's Linear team and perimeter (spec §3, ADR 0024);
	// the passes need them. Read after the wildcards are expanded, so an expanded project gets
	// its team and perimeter too.
	if err := resolveProjects(ctx, &cfg, h); err != nil {
		err = fmt.Errorf("projects: %w", err)
		failAll(rec, "auto-merge", projectsWith(cfg, func(p config.Project) bool { return p.AutoMerge != nil }), err)
		failAll(rec, "dispatch", projectsWith(cfg, func(p config.Project) bool { return p.Dispatch != nil }), err)
		return errors.Join(expErr, err, flushEvents(ctx, cfg, h, rec))
	}
	// The backoff state (docs/bosun.md, "Backoff") is read once and written once, under the lock.
	base, maxWait := cfg.Backoff.Durations()
	bo, err := backoff.Open(filepath.Join(dir, backoff.File), base, maxWait)
	if err != nil {
		return errors.Join(expErr, err, flushEvents(ctx, cfg, h, rec))
	}
	// The note is refreshed before the passes (step 0, ADR 0015): merged work is DONE, finished
	// tabs are closed and their slots free when the dispatch pass counts them. A failure is an event
	// and the passes run on the note as it is.
	// A pass whose GitHub rate-limit budget is low is held, the refresh too, since it reads
	// GitHub; the others still run.
	held := holdForBudget(ctx, cfg, stdout, h, rec)
	low = len(held) > 0
	bo.Active = active && !low
	// What the sandboxed harnesses lack is checked once, before any pass (docs/bosun.md,
	// "Preflight"): the dispatch pass holds the work that would resolve to a failing one.
	failing, preflightErr := preflight(ctx, cfg, stdout, h, rec, dir)
	qm := newQuotaLog(func() quota.Meter { return quotaMeter(cfg, h) })
	refreshErr := skippable(held, "refresh", func() error { return refreshNote(ctx, cfg, stdout, h, rec, mark) })
	err = errors.Join(expErr, preflightErr, refreshErr,
		skippable(held, "auto-merge", func() error { return mergePass(ctx, cfg, stdout, h, rec, bo, mark) }),
		skippable(held, "dispatch", func() error { return dispatchPass(ctx, cfg, stdout, h, rec, dir, bo, failing, off, mark, qm) }))
	changed = changed || bo.Changed()
	err = errors.Join(err, bo.Save(), flushEvents(ctx, cfg, h, rec))
	// The pulse comes last, so it counts what this tick wrote.
	err = errors.Join(err, pulseStep(ctx, cfg, stdout, h, qm))
	return errors.Join(err, qm.write(stdout))
}

// refreshNote runs the worklog's refresh (docs/bosun.md, Commands), for a config with a pass that
// reads the records, which needs no journal. What the worklog's guards leave for
// later is no failure. Its failure is raised as an event and returned; success clears the event.
func refreshNote(ctx context.Context, cfg config.Config, stdout io.Writer, h host, ev events.Sink, changed func()) error {
	if !slices.ContainsFunc(slices.Collect(maps.Values(cfg.Projects)), func(p config.Project) bool { return p.Dispatch != nil || p.AutoMerge != nil }) {
		return nil
	}
	wl, err := worklogClient(cfg, h)
	var r worklog.Refreshed
	if err == nil {
		r, err = wl.Refresh(ctx)
	}
	if err != nil {
		ev.Raise(events.RefreshFailed(err))
		return fmt.Errorf("refresh: %w", err)
	}
	ev.Clear(events.Refresh, "")
	if r.Applied > 0 {
		changed()
		_, _ = fmt.Fprintf(stdout, "bosun: refreshed the note: %d change(s)\n", r.Applied)
	}
	for _, held := range r.Held {
		_, _ = fmt.Fprintf(stdout, "bosun: refresh: %s: publish held: %s\n", held.Item, held.Reason)
	}
	for _, w := range r.Warnings {
		_, _ = fmt.Fprintf(stdout, "bosun: refresh: %s\n", w)
	}
	return nil
}

// resolveProjects sets each project's Linear source and accounts perimeter in cfg from the
// worklog's config, through `worklog note projects`. A config with no project that has a
// dispatch or an auto_merge table looks up no worklog.
func resolveProjects(ctx context.Context, cfg *config.Config, h host) error {
	if !slices.ContainsFunc(slices.Collect(maps.Values(cfg.Projects)), func(p config.Project) bool { return p.Dispatch != nil || p.AutoMerge != nil }) {
		return nil
	}
	wl, err := worklogClient(*cfg, h)
	if err != nil {
		return err
	}
	pcs, err := wl.Projects(ctx)
	if err != nil {
		return err
	}
	cfg.ResolveAccounts(pcs.AccountsFor)
	cfg.Triage.FollowupLabel = pcs.FollowupLabel
	byRepo := map[string]config.LinearSource{}
	for repo := range cfg.Projects {
		if l, ok := pcs.LinearFor(repo); ok {
			byRepo[repo] = config.LinearSource{Team: l.Team, Project: l.Project}
		}
	}
	return errors.Join(cfg.ResolveLinear(byRepo), cfg.ResolveAccountKinds(pcs.AccountKinds))
}

// expandProjects is cfg with its <owner>/* tables turned into projects, listed live through gh
// (config.Config.Expand): the repos left out for want of a checkout are said on out, and an owner
// whose listing fails is raised as the failure of its `<owner>/*` project, to be written with the
// other events, and is in the error returned beside the config, which has the other owners' repos:
// the passes run on. With no wildcard, nothing is looked up.
func expandProjects(ctx context.Context, cfg config.Config, h host, out io.Writer, ev events.Sink) (config.Config, error) {
	if len(cfg.Wildcards) == 0 {
		return cfg, nil
	}
	var run tracker.Runner
	if gh, err := h.lookPath("gh"); err != nil {
		run = func(context.Context, ...string) ([]byte, error) { return nil, err }
	} else {
		run = runner(gh, h.environ)
	}
	has := h.isDir
	if has == nil {
		has = func(string) bool { return false }
	}
	cfg, ex := cfg.Expand(ctx, tracker.NewGitHub(run), has)
	var errs []error
	for _, line := range ex.Skipped {
		if _, err := fmt.Fprintf(out, "bosun: %s\n", line); err != nil {
			errs = append(errs, err)
		}
	}
	for _, f := range ex.Failed {
		ev.Raise(events.PassFailed("repo listing", f.Key(), f.Err))
		errs = append(errs, fmt.Errorf("projects.%q: %w", f.Key(), f.Err))
	}
	return cfg, errors.Join(errs...)
}

// skippable runs pass unless the budget check held it.
func skippable(held map[string]bool, name string, pass func() error) error {
	if held[name] {
		return nil
	}
	return pass()
}

// passResources are the GitHub rate-limit resources each pass draws on: the merge pass reads and
// merges through gh api; the dispatch pass lists issues, which gh answers through GraphQL and
// search, and reads PRs.
var passResources = map[string][]tracker.Resource{
	"refresh":    {tracker.Core, tracker.GraphQL},
	"auto-merge": {tracker.Core, tracker.GraphQL},
	"dispatch":   {tracker.Core, tracker.GraphQL, tracker.Search},
}

// holdForBudget reads GitHub's remaining rate-limit budget, which costs none, before the passes,
// and returns the passes to skip: those that draw on a resource below [github] budget_floor. It
// prints one line and raises one event for the hold, which belongs to no project: its item is
// one of the note's `## Bosun` section (spec §4.1). It clears the event once every resource is
// above the floor. A budget it cannot read holds nothing and changes no event: the passes run,
// as they did before the check.
func holdForBudget(ctx context.Context, cfg config.Config, stdout io.Writer, h host, ev events.Sink) map[string]bool {
	floor := cfg.GitHub.Floor()
	var active []string // the passes that call GitHub
	for _, name := range []string{"refresh", "auto-merge", "dispatch"} {
		repos := projectsWith(cfg, func(p config.Project) bool {
			switch name {
			case "refresh":
				return p.AutoMerge != nil || p.Dispatch != nil
			case "auto-merge":
				return p.AutoMerge != nil
			}
			return p.Dispatch != nil
		})
		if len(repos) == 0 {
			continue
		}
		active = append(active, name)
	}
	if floor == 0 || len(active) == 0 {
		return nil // nothing to protect
	}
	gh, err := h.lookPath("gh")
	if err != nil {
		return nil // nothing to check with: the passes report a missing gh
	}
	budgets, err := tracker.ReadBudgets(ctx, runner(gh, h.environ))
	if err != nil {
		_, _ = fmt.Fprintf(stdout, "bosun: GitHub rate-limit budget unknown, running the passes: %v\n", err)
		return nil
	}
	held := map[string]bool{}
	var lows []tracker.Low
	for _, name := range active {
		if l := budgets.Low(floor, passResources[name]...); len(l) > 0 {
			held[name] = true
			for _, x := range l {
				if !slices.ContainsFunc(lows, func(y tracker.Low) bool { return y.Resource == x.Resource }) {
					lows = append(lows, x)
				}
			}
		}
	}
	if len(lows) == 0 {
		ev.Clear(events.Budget, "")
		return nil
	}
	what := tracker.Describe(lows)
	_, _ = fmt.Fprintf(stdout, "bosun: GitHub rate-limit budget is low (%s): skipping the %s pass(es) until the reset\n",
		what, strings.Join(slices.Sorted(maps.Keys(held)), ", "))
	ev.Raise(events.BudgetLow(what))
	return held
}

// flushEvents writes the events the passes reported into today's note, through the worklog. With
// no worklog to call, they go to the output alone.
func flushEvents(ctx context.Context, cfg config.Config, h host, rec *events.Recorder) error {
	if rec.Empty() {
		return nil // no pass ran: no worklog to look up
	}
	wl, err := worklogClient(cfg, h)
	if err != nil {
		return rec.Flush(ctx, noNotes{err})
	}
	return rec.Flush(ctx, wl)
}

// noNotes is the notes of a tick that has no worklog: every call fails with why.
type noNotes struct{ why error }

func (n noNotes) Day(context.Context) (worklog.Day, error) { return worklog.Day{}, n.why }
func (n noNotes) UpsertItem(context.Context, worklog.NewItem) (worklog.Item, error) {
	return worklog.Item{}, n.why
}
func (n noNotes) Record(context.Context, worklog.RecordBy) (worklog.Item, bool, error) {
	return worklog.Item{}, false, n.why
}
func (n noNotes) OpenWorkspace(context.Context, string) (bool, error) {
	return false, n.why
}
func (n noNotes) Transition(context.Context, string, string, string) error {
	return n.why
}

// failAll reports that the pass of every project of repos failed with err, for a failure before
// any project is looked at.
func failAll(ev events.Sink, pass string, repos []string, err error) {
	for _, repo := range repos {
		ev.Raise(events.PassFailed(pass, repo, err))
	}
}

// mergePass runs the auto-merge pass for the projects whose config has a policy. With none, it
// looks up neither gh nor the worklog. A Linear workspace in cfg gives it Linear access, to read
// the issue of a Linear-dispatched PR; a project with a private tracker gives it beadwork's, to
// read the task of a PR dispatched from one.
func mergePass(ctx context.Context, cfg config.Config, stdout io.Writer, h host, ev events.Sink, bo *backoff.Store, changed func()) error {
	if !slices.ContainsFunc(slices.Collect(maps.Values(cfg.Projects)), func(p config.Project) bool { return p.AutoMerge != nil }) {
		return nil
	}
	repos := projectsWith(cfg, func(p config.Project) bool { return p.AutoMerge != nil })
	gh, err := h.lookPath("gh")
	if err != nil {
		failAll(ev, "auto-merge", repos, err)
		return fmt.Errorf("auto-merge: %w", err)
	}
	wl, err := worklogClient(cfg, h)
	if err != nil {
		failAll(ev, "auto-merge", repos, err)
		return fmt.Errorf("auto-merge: %w", err)
	}
	p := automerge.Pass{
		GitHub:  automerge.NewGitHub(h.ghCache.Wrap(runner(gh, h.environ))),
		Notes:   wl,
		Out:     stdout,
		Events:  ev,
		Backoff: bo,
		Changed: changed,
	}
	if len(cfg.Linear) > 0 {
		p.Linear = tracker.NewLinear(&http.Client{Timeout: time.Minute}, h.linear, linearKeys(cfg, h))
	}
	if bw := beadwork(cfg, h); bw != nil {
		p.Beadwork = bw
	}
	return p.Run(ctx, cfg.Projects)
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

// worklogClient is the client of the worklog's CLI that cfg names: [worklog] command, an absolute
// path or a name looked up on PATH, and its --config.
func worklogClient(cfg config.Config, h host) (*worklog.Client, error) {
	name := cfg.Worklog.Command
	if name == "" {
		name = config.WorklogCommand
	}
	path := name
	if !filepath.IsAbs(path) {
		var err error
		if path, err = h.lookPath(name); err != nil {
			return nil, fmt.Errorf("worklog: %w", err)
		}
	}
	return worklog.New(runner(path, h.environ), cfg.Worklog.Config), nil
}

// dispatchPass runs the dispatch pass for the projects whose config has a dispatch table; off is
// those that have one and are switched off. With neither, it looks up neither gh, the worklog nor
// Linear. A GitHub project's issues need gh on PATH; with it missing the pass reports each such project and still serves the Linear ones.
func dispatchPass(ctx context.Context, cfg config.Config, stdout io.Writer, h host, ev events.Sink, dir string, bo *backoff.Store, failing map[string][]string, off []string, changed func(), q dispatch.Quota) error {
	if len(off) == 0 && !slices.ContainsFunc(slices.Collect(maps.Values(cfg.Projects)), func(p config.Project) bool { return p.Dispatch != nil }) {
		return nil
	}
	wl, err := worklogClient(cfg, h)
	if err != nil {
		failAll(ev, "dispatch", projectsWith(cfg, func(p config.Project) bool { return p.Dispatch != nil }), err)
		return fmt.Errorf("dispatch: %w", err)
	}
	p := dispatch.Pass{Notes: wl, Out: stdout, Events: ev, Backoff: bo, Quota: q, Preflight: failing, Off: off, Changed: changed}
	// With no stale_after the check is off: no state is kept, and none is left to age.
	if dir != "" {
		path := filepath.Join(dir, stale.File)
		if after := cfg.Dispatch.Stale(); after > 0 {
			if p.Stale, err = stale.Open(path, after); err != nil {
				return fmt.Errorf("dispatch: %w", err)
			}
			p.Stale.Now = h.nowTime
		} else if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("dispatch: %w", err)
		}
	}
	if dir != "" {
		if p.Breaker, err = breaker.Open(filepath.Join(dir, breaker.File)); err != nil {
			return fmt.Errorf("dispatch: %w", err)
		}
	}
	// The rituals are checked first (ADR 0019): a due one holds back what its scope covers, and a
	// check that cannot run holds back everything.
	p.Rituals, p.RitualsErr = wl.Rituals(ctx)
	if gh, err := h.lookPath("gh"); err == nil {
		p.GitHub = tracker.NewGitHub(h.ghCache.Wrap(runner(gh, h.environ)))
		p.Reviews = automerge.NewGitHub(h.ghCache.Wrap(runner(gh, h.environ)))
	}
	// Without rex the unblock step leaves a running worker to the worklog's own guard.
	if path, err := h.lookPath("rex"); err == nil {
		p.Agents = rexAgents{rex.New(path, h.environ)}
	}
	if len(cfg.Linear) > 0 {
		p.Linear = tracker.NewLinear(&http.Client{Timeout: time.Minute}, h.linear, linearKeys(cfg, h))
	}
	if bw := beadwork(cfg, h); bw != nil {
		p.Beadwork = bw
		p.Git = private.GitRunner(h.path("git"), h.environ) // `me` is git's user.name in the project's checkout
	}
	// The ready issues are kept between passes in the state directory, so a pass asks GitHub for
	// the changes since the last (docs/bosun.md). The pass's start is the clock. No state
	// directory keeps none: every listing is full.
	var path string
	if dir != "" {
		path = filepath.Join(dir, readystate.File)
	}
	p.Ready = readystate.Open(path, h.nowTime())
	err = p.Run(ctx, cfg)
	if serr := p.Ready.Save(); serr != nil {
		// Losing the state only costs the next pass a full list: say so, and do not fail the tick.
		_, _ = fmt.Fprintf(stdout, "dispatch: %v; the next pass lists in full\n", serr)
	}
	return errors.Join(err, p.Stale.Save(), p.Breaker.Save())
}

// agyTimeout bounds `agy usage --json`, which makes no model call.
const agyTimeout = 30 * time.Second

// quotaMeter reads each quota's usage for the quota hold (ADR 0020, ADR 0024): claude's from the
// worklog's cache directory, where `worklog quota record` keeps it (refreshed by an account's
// usage_command or token_command when configured), antigravity's from `agy usage --json` when agy is on PATH.
// [quota] pace_margin is the margin, and grace the floor.
func quotaMeter(cfg config.Config, h host) quota.Meter {
	m := quota.Meter{Dir: quota.CacheDir(h.getenv("XDG_CACHE_HOME"), h.home), Margin: cfg.Quota.PaceMargin, Grace: cfg.Quota.Grace, Now: h.now}
	if agy, err := h.lookPath("agy"); err == nil {
		m.Agy = func(ctx context.Context) ([]byte, error) {
			ctx, cancel := context.WithTimeout(ctx, agyTimeout)
			defer cancel()
			return command.Run(ctx, agy, "", h.environ, []string{"usage", "--json"})
		}
	}
	for name, acct := range cfg.Account {
		var run quota.Runner
		switch {
		case len(acct.UsageCommand) > 0:
			run = quota.CommandRunner(acct.UsageCommand, h.lookPath, h.environ)
		case len(acct.TokenCommand) > 0:
			run = quota.TokenRunner(acct.TokenCommand, h.lookPath, h.environ, &http.Client{}, h.usage)
		default:
			continue
		}
		if m.Claude == nil {
			m.Claude = map[string]quota.Runner{}
		}
		m.Claude[name] = run
	}
	return m
}

// verifyPrivate refuses a project whose private remote has origin's URL (ADR 0017). Load checks
// the remote's name and reads no repo, so the URLs, which `git remote get-url` reads in the
// project's checkout, are compared here, once per pass and only for projects that have a private
// tracker. A remote that is not one of the checkout's is no failure: the project's private
// config is dropped from cfg before any tracker is built, so its tasks are neither picked, read
// nor written, and the pass says so on out, as it does its other per-project reports.
func verifyPrivate(ctx context.Context, cfg *config.Config, h host, out io.Writer) error {
	var errs []error
	var git private.Git // looked up at the first private project: a config with none needs no git
	for _, repo := range slices.Sorted(maps.Keys(cfg.Projects)) {
		p := cfg.Projects[repo].Private
		if p == nil {
			continue
		}
		if git == nil {
			git = private.GitRunner(h.path("git"), h.environ)
		}
		err := private.Verify(ctx, git, cfg.Checkout(repo), p.Remote)
		if private.Off(err) {
			pr := cfg.Projects[repo]
			pr.Private = nil
			cfg.Projects[repo] = pr
			if cfg.PrivateOff == nil {
				cfg.PrivateOff = map[string]string{}
			}
			cfg.PrivateOff[repo] = err.Error()
			if _, werr := fmt.Fprintf(out, "bosun: %s: %v\n", repo, err); werr != nil {
				errs = append(errs, werr)
			}
		} else if err != nil {
			errs = append(errs, fmt.Errorf("projects.%q.private: %w", repo, err))
		}
	}
	return errors.Join(errs...)
}

// path is the executable name found on PATH, "" when it is not.
func (h host) path(name string) string {
	p, _ := h.lookPath(name)
	return p
}

// beadwork is the private trackers of the projects of cfg that have one, each synced around its
// reads and writes (ADR 0017); nil when none has. bw runs in the project's main checkout, <projects.root>/<owner>/<repo>, and is looked up only when a call needs it.
func beadwork(cfg config.Config, h host) *tracker.SyncedBeadwork {
	dirs := map[string]string{}
	for repo, pr := range cfg.Projects {
		if pr.Private != nil {
			dirs[repo] = cfg.Checkout(repo)
		}
	}
	if len(dirs) == 0 {
		return nil
	}
	return tracker.NewSyncedBeadwork(tracker.NewBeadwork(private.BeadworkRunner(h.path("bw"), h.environ), private.Checkouts(dirs)))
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
func linearKeys(cfg config.Config, h host) map[string]tracker.Key {
	keys := make(map[string]tracker.Key, len(cfg.Linear))
	for ws, l := range cfg.Linear {
		argv := l.APIKeyCommand
		keys[ws] = tracker.OnceKey(func(ctx context.Context) ([]byte, error) {
			path, err := h.lookPath(argv[0])
			if err != nil {
				return nil, fmt.Errorf("linear.%s.api_key_command: %w", ws, err)
			}
			out, err := command.Run(ctx, path, "", h.environ, argv[1:])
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
