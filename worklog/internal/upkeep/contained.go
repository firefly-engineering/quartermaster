package upkeep

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/firefly-engineering/quartermaster/internal/vocab"
	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/container"
	"github.com/firefly-engineering/quartermaster/worklog/internal/filelock"
	"github.com/firefly-engineering/quartermaster/worklog/internal/machine"
)

// Containers is what the containers of one machine start from, the bases and volumes in its Docker.
type Containers interface {
	// Look has do look at them, for a bounded time. The store it is given has no base.
	Look(ctx context.Context, do func(context.Context, container.Store) error) error
	// Remove removes a base or a volume, by its name. Docker refuses one that a container uses.
	Remove(ctx context.Context, name string) error
}

// pruneContainers starts the removal of the bases and volumes that no run can use, of this machine and of every other that
// declares containers, all asked at once, and tells what the removals before did.
func (t *tending) pruneContainers(ctx context.Context) {
	if err := t.tell(); err != nil {
		t.warn("%v", err)
	}
	machines := t.pruned()
	if err := t.forgetTimes(machines); err != nil {
		t.warn("%v", err)
	}
	var all sync.WaitGroup
	for _, m := range machines {
		all.Go(func() {
			if err := t.pruneOn(ctx, m); err != nil && !away(err) {
				t.warn("%s", unpruned(m, err))
			}
		})
	}
	all.Wait()
}

// pruned is the machines whose containers' bases and volumes are pruned, "" for this one.
func (t *tending) pruned() []string {
	machines := []string{""}
	for name := range t.Config.Machine {
		if t.Config.Elsewhere(name) && t.Config.Declares(name, config.KindContainer) {
			machines = append(machines, name)
		}
	}
	return machines
}

// away reports whether err is that a machine is not reachable, which the refresh says. One that did not finish in time may answer
// all but its Docker.
func away(err error) bool {
	return errors.Is(err, machine.ErrNotReachable) && !errors.Is(err, context.DeadlineExceeded)
}

// unpruned says that nothing is removed on machine m for err.
func unpruned(m string, err error) string {
	where := "this machine"
	if m != "" {
		where = "machine " + m
	}
	return fmt.Sprintf("no base or volume of containers is removed on %s: %v", where, err)
}

// named is name, of a base or a volume on machine m, as it is told.
func named(m, name string) string {
	if m != "" {
		return m + ":" + name
	}
	return name
}

// removalOf is what the failures to remove name from machine m are kept by, apart from those to prepare it.
func removalOf(m, name string) string { return "the removal of " + named(m, name) }

// looks is do, all the looks at one machine, for no longer than looking.
func looks(ctx context.Context, do func(context.Context) error) error {
	bounded, stop := context.WithTimeout(ctx, looking)
	defer stop()
	err := do(bounded)
	if err != nil && bounded.Err() != nil && ctx.Err() == nil {
		return fmt.Errorf("the looks at what is there did not finish within %s: %w: %w", looking, bounded.Err(), err)
	}
	return err
}

// outcome is what a removal did, kept for the next Tend to tell.
type outcome struct {
	Removed  []string `json:"removed,omitempty"`
	Warnings []string `json:"warnings,omitempty"`
}

// outcomes is where the outcome of each machine's removal is, in a file named as its place.
func (k Keeper) outcomes() string { return filepath.Join(k.Dir, "removed") }

// tell gives what the removals that ended did, once. One that was killed told what it did until then.
func (t *tending) tell() error {
	files, err := filepath.Glob(filepath.Join(t.outcomes(), "*.json"))
	for _, file := range files {
		release, held := t.place(strings.TrimSuffix(filepath.Base(file), ".json")).try()
		if errors.Is(held, filelock.ErrHeld) {
			continue // it may be writing still
		}
		if held != nil {
			err = errors.Join(err, held)
			continue
		}
		var did outcome
		read(file, &did)
		gone := remove(file)
		release()
		if gone != nil { // it would be told again at each tick
			err = errors.Join(err, gone)
			continue
		}
		t.out.Removed = append(t.out.Removed, did.Removed...)
		for _, w := range did.Warnings {
			t.warn("%s", w)
		}
	}
	return err
}

// unusedOn is the file that keeps since when what the containers of machine start from is unused.
func (t *tending) unusedOn(machine string) string {
	return filepath.Join(t.Dir, "unused", filepath.Base(t.place(machine).at)+".json")
}

// forgetTimes removes what is kept of any machine but those: one that is configured again later starts anew.
func (t *tending) forgetTimes(machines []string) error {
	files, err := filepath.Glob(filepath.Join(t.Dir, "unused", "*.json"))
	for _, file := range files {
		if !slices.ContainsFunc(machines, func(m string) bool { return t.unusedOn(m) == file }) {
			err = errors.Join(err, remove(file))
		}
	}
	return err
}

// pruneOn is prune for the containers of machine m, "" for this one, but that it starts a process for the removal, which takes minutes for a
// whole nix store, and hands it the machine's place, so that no preparation runs beside it. The place is not held for the looks before, so
// Remove looks again. While something has the place, or is about to, the times go on and nothing is
// removed. An err is that nothing could be told, and then the times stay as they are.
func (t *tending) pruneOn(ctx context.Context, m string) error {
	c, err := t.Containers(m)
	if c == nil || err != nil {
		return err
	}
	at := t.place(m)
	now, busy, release, err := t.underWay(at)
	if err != nil {
		return err
	}
	release()
	if busy && now.removal() {
		return nil // its Docker may be slow to answer meanwhile
	}
	removes := map[string]time.Time{}
	if err := looks(ctx, func(ctx context.Context) error {
		unused, err := t.unusedContained(ctx, m, c)
		if err != nil {
			return err
		}
		since, due := t.expired(t.unusedOn(m), unused)
		if err := write(t.unusedOn(m), since); err != nil || busy {
			return err
		}
		for _, name := range due {
			if t.Now().Before(t.failure(removalOf(m, name)).retry(t.in)) {
				continue
			}
			used, err := inUse(ctx, c, name)
			if err != nil {
				return err
			}
			if !used {
				removes[name] = since[name]
			}
		}
		return nil
	}); err != nil || len(removes) == 0 {
		return err
	}
	_, busy, release, err = t.underWay(at)
	if err != nil {
		return err
	}
	defer release()
	if busy {
		return nil // a preparation came meanwhile
	}
	if err := at.set(running{Since: t.Now(), Auto: true, Starting: true, Removes: removes, Projects: t.repos}); err != nil {
		return err
	}
	log := filepath.Join(t.Dir, "logs", "removals", filepath.Base(at.at)+".log")
	if err = os.MkdirAll(filepath.Dir(log), 0o755); err == nil {
		err = t.StartRemoval(m, log)
	}
	if err != nil {
		return errors.Join(err, at.clear())
	}
	return nil
}

// Remove removes the bases and volumes on machine m, "" for this one, that Tend started it for, saying each, and keeps what it
// did for the next Tend to tell. went is whether something went. Each is looked at again just before, and stays when a run can use it again. It starts on
// none once it has run for removing: the next Tend finds the rest. One that fails is tried again only after a while, as a preparation is, so that
// it does not keep the others from going. It
// does nothing when something else took the machine's place meanwhile.
func (k Keeper) Remove(ctx context.Context, m string, say func(line string)) (went bool, err error) {
	wait, stop := context.WithTimeout(ctx, handover/2) // the Tend that started it may hold the place still
	defer stop()
	p := k.place(m)
	release, err := p.take(wait)
	if err != nil {
		if ctx.Err() == nil && errors.Is(err, context.DeadlineExceeded) {
			say("a preparation runs already")
			return false, nil
		}
		return false, err
	}
	defer release()
	r, ok := p.get()
	if !ok || !r.removal() || !r.Starting {
		say("nothing is to be removed any more")
		return false, nil
	}
	start := k.Now()
	r.Starting, r.Since = false, start
	if err := p.set(r); err != nil {
		return false, err
	}
	defer func() { err = errors.Join(err, p.clear()) }()
	over := func() bool { return ctx.Err() != nil || k.Now().Sub(start) >= removing }
	file := filepath.Join(k.outcomes(), filepath.Base(p.at)+".json")
	var did outcome
	read(file, &did) // what the removal before did, when no Tend has told it yet
	warn := func(line string) error {
		line, _, _ = strings.Cut(line, "\n")
		say(line)
		did.Warnings = append(did.Warnings, line)
		return write(file, did)
	}
	for _, name := range slices.Sorted(maps.Keys(r.Removes)) {
		if over() {
			break
		}
		c, err := k.unusedStill(ctx, m, name, r.Projects)
		if err != nil {
			if ctx.Err() == nil && !away(err) {
				return went, warn(unpruned(m, err))
			}
			say(unpruned(m, err))
			break
		}
		if c == nil {
			say(named(m, name) + ": not unused any more, or gone")
			continue
		}
		if over() { // the look took the time that was left
			break
		}
		if failed := c.Remove(ctx, name); failed != nil {
			if ctx.Err() == nil && !away(failed) {
				err = k.fail(removalOf(m, name), failed.Error())
			}
			if err := errors.Join(err, warn(fmt.Sprintf("%s, unused, is not removed: %v", named(m, name), failed))); err != nil {
				return went, err
			}
			if errors.Is(failed, machine.ErrNotReachable) || errors.Is(failed, context.DeadlineExceeded) {
				break // the rest would wait as long
			}
			continue
		}
		went = true
		line := removedLine(named(m, name), r.Removes[name])
		say(line)
		did.Removed = append(did.Removed, line)
		if err := errors.Join(write(file, did), k.forget(removalOf(m, name))); err != nil {
			return went, err
		}
	}
	return went, ctx.Err()
}

// unusedStill is the Containers of machine m to remove name from, nil when that is not unused any more, by the configuration, the
// trunks and the containers as they are now. projects are known beside those found here.
func (k Keeper) unusedStill(ctx context.Context, m, name string, projects []string) (c Containers, err error) {
	if k.Afresh != nil {
		if k, err = k.Afresh(); err != nil {
			return nil, err
		}
	}
	t := &tending{Keeper: k, in: vocab.Tend{Projects: projects}}
	if !k.Config.Prepare.Auto || !slices.Contains(t.pruned(), m) {
		return nil, nil
	}
	if c, err = k.Containers(m); c == nil || err != nil {
		return nil, err
	}
	t.repos = t.known()
	still := false
	err = looks(ctx, func(ctx context.Context) error {
		unused, err := t.unusedContained(ctx, m, c)
		if err != nil || !slices.Contains(unused, name) {
			return err
		}
		used, err := inUse(ctx, c, name)
		still = !used
		return err
	})
	if err != nil || !still {
		return nil, err
	}
	return c, nil
}

// inUse reports whether a container uses name, a base or a volume. Its time goes on meanwhile.
func inUse(ctx context.Context, c Containers, name string) (used bool, err error) {
	err = c.Look(ctx, func(ctx context.Context, s container.Store) (err error) {
		used, err = s.InUse(ctx, name)
		return err
	})
	return used, err
}

// unusedContained is the bases and volumes on machine m that no run can start from any more; a container may use one still (inUse). An err is
// that this cannot be told.
func (t *tending) unusedContained(ctx context.Context, m string, c Containers) ([]string, error) {
	keep := map[string]bool{}
	var envs []string
	for _, name := range slices.Sorted(maps.Keys(t.Config.Environment)) {
		env := t.Config.Environment[name]
		if env.Kind != config.KindContainer {
			continue
		}
		if keys := env.Missing(); len(keys) > 0 { // it may be the environment of any
			return nil, fmt.Errorf("environment %q lacks %s", name, strings.Join(keys, ", "))
		}
		envs = append(envs, name)
		keep[container.Store{Base: env.Base}.Tag()] = true
	}
	var stock container.Stock
	if err := c.Look(ctx, func(ctx context.Context, s container.Store) (err error) {
		stock, err = s.Stock(ctx)
		return err
	}); err != nil {
		return nil, err
	}
	known := map[string]bool{} // the volumes whose project is
	for _, repo := range t.repos {
		has := false
		for _, v := range stock.Volumes {
			if container.Of(v, repo) {
				known[v], has = true, true
			}
		}
		if !has {
			continue
		}
		if err := t.keepVolumes(ctx, m, c, repo, envs, keep); err != nil {
			return nil, err
		}
	}
	if len(known) < len(stock.Volumes) {
		if err := t.listed(); err != nil {
			return nil, err // the project of any other may have its checkout there
		}
	}
	return slices.DeleteFunc(slices.Concat(stock.Bases, stock.Volumes), func(name string) bool { return keep[name] }), nil
}

// keepVolumes adds to keep the volumes on m that are kept for the runs of repo in the environments envs: the current one of
// each that its new runs work in there or that an open run was claimed in, and, until that is there, the last one made, from which it is filled.
func (t *tending) keepVolumes(ctx context.Context, m string, c Containers, repo string, envs []string, keep map[string]bool) error {
	for _, env := range envs {
		if t.containerOf(repo, m) != env {
			open, err := t.OpenRunIn(repo, env)
			if err != nil {
				return err
			}
			if !open {
				continue
			}
		}
		p, err := t.Contained(repo, env, m)
		if err != nil {
			return err
		}
		current, ready, err := p.Prepared(ctx, repo)
		if err != nil {
			return err
		}
		keep[current] = true
		if ready {
			continue
		}
		if err := c.Look(ctx, func(ctx context.Context, s container.Store) error {
			last, err := s.Last(ctx, repo, current)
			keep[last] = true
			return err
		}); err != nil {
			return err
		}
	}
	return nil
}

// containerOf is the container environment that new runs of repo work in on machine m, "" for none.
func (t *tending) containerOf(repo, m string) string {
	on := func(of string) bool {
		if m != "" {
			return of == m
		}
		return !t.Config.Elsewhere(of) && (of == "" || t.Config.Declares(of, config.KindContainer))
	}
	if !slices.ContainsFunc(t.Config.Pool(repo), on) {
		return ""
	}
	return t.Config.EnvironmentFor(repo, config.KindContainer)
}
