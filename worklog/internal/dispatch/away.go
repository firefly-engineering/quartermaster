package dispatch

import (
	"cmp"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/firefly-engineering/quartermaster/internal/command"
	"github.com/firefly-engineering/quartermaster/internal/rex"
	"github.com/firefly-engineering/quartermaster/worklog/internal/environment"
	"github.com/firefly-engineering/quartermaster/worklog/internal/machine"
	"github.com/firefly-engineering/quartermaster/worklog/internal/publish"
	"github.com/firefly-engineering/quartermaster/worklog/internal/sandbox"
)

// spot is the machine a run's checkout is on, as a dispatch reaches it.
type spot struct {
	name string // its name in the configuration; "" is this one with none
	away bool   // it is another than this one, reached through m and rex alone
	root string // the directory that holds the checkouts there
	m    machine.Machine
	rex  rex.Client    // each of its calls bounded by machine.StepWait, on another machine
	wait time.Duration // Dispatcher.wait
}

// within is machine.Within on s, another machine: a later stage is started under the run lock, which
// one that stops answering must not hold.
func (s spot) within(ctx context.Context, wait time.Duration, do func(context.Context) error) error {
	return machine.Within(ctx, s.name, cmp.Or(s.wait, wait), do)
}

// look is machine.Look on s, another machine, bounded.
func (s spot) look(ctx context.Context, paths ...string) (found []machine.Found, err error) {
	err = s.within(ctx, machine.StepWait, func(ctx context.Context) (err error) {
		found, err = machine.Look(ctx, s.m, paths...)
		return err
	})
	return found, err
}

// spot is the machine called name, a run's. One that is not configured, or says no directory, is refused.
func (d Dispatcher) spot(name string) (spot, error) {
	c := d.client()
	if !d.Config.Elsewhere(name) {
		return spot{name: name, root: d.Config.Dispatch.WorkspaceRoot, m: machine.Local(d.Host), rex: c}, nil
	}
	conf, ok := d.Config.Machine[name]
	m := d.Machines[name]
	switch {
	case !ok:
		return spot{}, notConfigured(name)
	case conf.WorkspaceRoot == "":
		return spot{}, noRoot(name)
	case m == nil:
		return spot{}, fmt.Errorf("machine %q cannot be reached from here", name)
	}
	at := spot{name: name, away: true, root: conf.WorkspaceRoot, m: m, rex: m.Rex(), wait: d.wait}
	at.rex.Patience = c.Patience
	if run := at.rex.Run; run != nil {
		at.rex.Run = func(ctx context.Context, args ...string) (out []byte, err error) {
			err = at.within(ctx, machine.StepWait, func(ctx context.Context) (err error) {
				out, err = run(ctx, args...)
				return err
			})
			return out, err
		}
	}
	return at, nil
}

// notConfigured is a run whose machine the configuration no longer has.
func notConfigured(name string) error {
	return fmt.Errorf("its run is on machine %q, and the configuration has no [machine.%s]", name, name)
}

// noRoot is another machine with nowhere for a checkout.
func noRoot(name string) error {
	return fmt.Errorf("machine %q has no workspace_root: set machine.%s.workspace_root to the directory there for the runs' checkouts", name, name)
}

// checkRunCheckout refuses a run's checkout ws that is not there: an agent that goes on with the
// run's work would not find it in a new one.
func (s spot) checkRunCheckout(ctx context.Context, ws string) error {
	gone := fmt.Errorf("the run's checkout %s is gone", ws)
	if !s.away {
		if fi, err := os.Stat(ws); err != nil || !fi.IsDir() {
			return gone
		}
		return nil
	}
	found, err := s.look(ctx, ws)
	if err != nil {
		return fmt.Errorf("the run's checkout %s: %w", ws, err)
	}
	if !found[0].Dir || found[0].Link {
		return fmt.Errorf("%w from machine %s", gone, s.name)
	}
	return nil
}

// real is ws as an agent's cwd says it, with no link in it: rex reports the path the kernel has.
func (s spot) real(ctx context.Context, ws string) (string, error) {
	if !s.away {
		return resolvePath(ws), nil
	}
	found, err := s.look(ctx, ws)
	if err != nil || !found[0].Dir {
		return ws, err
	}
	real := ws
	err = s.within(ctx, machine.StepWait, func(ctx context.Context) (err error) {
		real, err = machine.RealPath(ctx, s.m, ws)
		return err
	})
	return real, err
}

// awayWorkspace is workspace for a run on another machine: always a clone, made from a bundle. One that is
// there is whole, as awayClone puts it there last.
func (d Dispatcher) awayWorkspace(ctx context.Context, at spot, project, ws, name string) (reused bool, err error) {
	found, err := at.look(ctx, ws, path.Join(ws, ".git"))
	switch {
	case err != nil:
		return false, err
	case found[0].Dir && !found[0].Link && found[1].Dir && !found[1].Link:
		return true, nil
	case found[0].Exists():
		return false, fmt.Errorf("on machine %s, %w", at.name, taken(ws))
	}
	return false, d.awayClone(ctx, at, project, ws, name)
}

// awayClone makes ws, on another machine, a clone of project at its trunk, as cloneWorkspace makes one
// here. That machine has no store of the project's to clone and no credential to fetch it with, so the
// trunk's history goes there as a bundle (ADR 0033), which holds nothing else of the project's store.
//
// It is made in the run's own directory there and moved to ws once whole: the machine may stop answering at
// any step, and at the removal of what that leaves too, and ws is taken for the run's when it is there.
func (d Dispatcher) awayClone(ctx context.Context, at spot, project, ws, name string) (err error) {
	if d.TempDir == "" {
		return errors.New("no temporary directory for the project's bundle")
	}
	names, err := sandbox.RunNames(d.Config, at.name, CheckoutAt(ws))
	if err != nil {
		return err
	}
	isJJ := IsJJ(project)
	remote, err := d.origin(ctx, project, isJJ)
	if err != nil {
		return err
	}
	store, err := d.gitDir(ctx, project, isJJ)
	if err != nil {
		return err
	}
	trunk, err := d.trunk(ctx, project, isJJ)
	if err != nil {
		return err
	}
	here := func(args ...string) (string, error) { return d.run(ctx, "git", d.Host.Git, "", args...) }
	branch := d.defaultBranch(ctx, cloneTarget{project: project, store: store, trunk: trunk, isJJ: isJJ,
		refs: func(args ...string) (string, error) { return here(append([]string{"--git-dir", store}, args...)...) }})

	tmp, err := os.MkdirTemp(d.TempDir, "qm-bundle-*")
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, os.RemoveAll(tmp)) }()
	// A bundle holds refs, and is made in a repository that has the trunk's alone, on the store's objects.
	bare, file := filepath.Join(tmp, "repository"), filepath.Join(tmp, "trunk.bundle")
	if _, err := here("init", "--quiet", "--bare", bare); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(bare, "objects", "info", "alternates"), []byte(filepath.Join(store, "objects")+"\n"), 0o644); err != nil {
		return err
	}
	refs := []string{sandbox.TrunkRef}
	if branch != "" {
		refs = append(refs, "refs/remotes/origin/"+branch)
	}
	for _, ref := range refs {
		if _, err := here("--git-dir", bare, "update-ref", ref, trunk); err != nil {
			return err
		}
	}
	if _, err := here(append([]string{"--git-dir", bare, "bundle", "create", "--quiet", file}, refs...)...); err != nil {
		return err
	}

	run := path.Join(append([]string{at.root}, names...)...)
	making := path.Join(run, "checkout-"+strings.ToLower(rand.Text()))
	there := func(ctx context.Context, program string, args ...string) error {
		_, err := at.m.Run(ctx, machine.Command{Program: program, Dir: run, Args: args})
		if err := command.Failure(program, args[:min(len(args), 4)], err); err != nil {
			return fmt.Errorf("on machine %s: %w", at.name, err)
		}
		return nil
	}
	git := func(args ...string) func(context.Context) error {
		return func(ctx context.Context) error { return there(ctx, "git", append([]string{"-C", making}, args...)...) }
	}
	bundle := path.Join(making, ".git", "trunk.bundle")
	steps := []func(context.Context) error{
		func(ctx context.Context) error { return machine.MkdirAll(ctx, at.m, path.Dir(ws)) },
		func(ctx context.Context) error { return machine.MkdirIn(ctx, at.m, at.root, 0o700, names...) },
		func(ctx context.Context) error { return there(ctx, "git", "init", "--quiet", making) },
		func(ctx context.Context) error { return at.m.CopyIn(ctx, file, bundle) },
		git("fetch", "--quiet", "--no-tags", bundle, "+refs/*:refs/*"),
		func(ctx context.Context) error { return machine.Remove(ctx, at.m, bundle) },
		git("remote", "add", "origin", withoutLogin(HTTPSURL(remote))),
		func(ctx context.Context) error { return excludeOn(ctx, at.m, path.Join(making, ".git")) },
		git("checkout", "--quiet", "--detach", trunk),
	}
	if branch != "" {
		steps = append(steps, git("symbolic-ref", "refs/remotes/origin/HEAD", "refs/remotes/origin/"+branch))
	}
	if isJJ {
		steps = append(steps, func(ctx context.Context) error {
			return there(ctx, "jj", "git", "init", "--colocate", "--config", "signing.behavior=drop", making)
		})
	} else {
		steps = append(steps, git("switch", "--quiet", "-c", name))
	}
	steps = append(steps, func(ctx context.Context) error { return machine.Rename(ctx, at.m, making, ws) })
	if err := at.within(ctx, machine.TransferWait, func(ctx context.Context) error {
		for _, step := range steps {
			if err := step(ctx); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		// What cannot be removed now goes with the run's directory.
		return errors.Join(err, machine.Undo(ctx, at.m, making))
	}
	return nil
}

// withoutLogin is the URL raw with no user or password in it, which an HTTP one may hold: no credential
// of the project's goes to another machine.
func withoutLogin(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.User == nil || u.Scheme != "https" && u.Scheme != "http" {
		return raw
	}
	u.User = nil
	return u.String()
}

// awayAgain readies ws, a run's clone on another machine that is used again, as fresh does one here: the
// report of the run before goes, unless keep, and origin's branches come in as a file.
func (d Dispatcher) awayAgain(ctx context.Context, at spot, project, ws string, keep bool) error {
	if err := at.within(ctx, machine.StepWait, func(ctx context.Context) error {
		if err := machine.MkdirIn(ctx, at.m, ws, 0o755, publish.ReportDir); err != nil {
			return err
		}
		if keep {
			return nil
		}
		if err := machine.Remove(ctx, at.m, path.Join(ws, publish.ReportFile)); err != nil {
			return fmt.Errorf("removing the previous run's report: %w", err)
		}
		return nil
	}); err != nil {
		return err
	}
	return d.originBundle(ctx, project, func(tmp string, bundle func(string) error) error {
		file := filepath.Join(tmp, "out.bundle")
		if err := bundle(file); err != nil {
			return err
		}
		return at.within(ctx, machine.TransferWait, func(ctx context.Context) error {
			to := path.Join(ws, OriginBundle)
			if err := machine.Remove(ctx, at.m, to); err != nil { // a directory left in its place too
				return err
			}
			return at.m.CopyIn(ctx, file, to)
		})
	})
}

// setAside is setReportAside of ws, a run's checkout, wherever it is.
func (s spot) setAside(ctx context.Context, ws string) (*asideReport, error) {
	if !s.away {
		return setReportAside(ws)
	}
	report := path.Join(ws, publish.ReportFile)
	a := &asideReport{report: report, aside: report + asideSuffix, m: s.m}
	found, err := s.look(ctx, path.Dir(report), report)
	switch {
	case err != nil:
		return nil, err
	case found[0].Exists() && (found[0].Link || !found[0].Dir):
		return nil, fmt.Errorf("on machine %s, %s is not a directory", s.name, path.Dir(report))
	case !found[1].Exists():
		return nil, nil
	}
	if err := s.within(ctx, machine.StepWait, func(ctx context.Context) error { return machine.Remove(ctx, s.m, a.aside) }); err != nil {
		return nil, err // one from before may be there still, which is not to be put back
	}
	if err := s.within(ctx, machine.StepWait, func(ctx context.Context) error { return rename(ctx, s.m, a.report, a.aside) }); err != nil {
		// It may have been done there all the same.
		return nil, errors.Join(err, a.restoreAway())
	}
	return a, nil
}

// restoreWait bounds putting a report back on another machine.
const restoreWait = time.Minute

// restoreAway is restore on another machine, done though the dispatch was given up on. A report that is
// not aside is where it was.
func (a *asideReport) restoreAway() error {
	ctx, cancel := context.WithTimeout(context.Background(), restoreWait)
	defer cancel()
	there, err := machine.Exists(ctx, a.m, a.aside)
	if err != nil || !there {
		return err
	}
	return rename(ctx, a.m, a.aside, a.report)
}

// rename moves from to to on m, where nothing is, following no link.
func rename(ctx context.Context, m machine.Machine, from, to string) error {
	_, err := m.Run(ctx, machine.Command{Program: "mv", Args: []string{"-f", "--", from, to}})
	return command.Failure("moving "+from+" to "+to, nil, err)
}

// removeAway removes ws, a checkout this dispatch made on another machine for a run claimed in claimed, with what its environment
// keeps of it.
func (d Dispatcher) removeAway(at spot, ws, claimed string) error {
	env, err := d.Environment.For(environment.Placed{Checkout: CheckoutAt(ws), Claimed: claimed, Machine: at.name})
	if err != nil {
		return err
	}
	if left := env.Remove(CheckoutAt(ws)); len(left) > 0 {
		return errors.New(strings.Join(left, "; "))
	}
	return nil
}
