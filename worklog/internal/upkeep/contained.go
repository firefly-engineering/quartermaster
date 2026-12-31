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
	machines := []string{""}
	for name := range t.Config.Machine {
		if t.Config.Elsewhere(name) && t.Config.Declares(name, config.KindContainer) {
			machines = append(machines, name)
		}
	}
	if err := t.forgetTimes(machines); err != nil {
		t.warn("%v", err)
	}
	var all sync.WaitGroup
	for _, m := range machines {
		all.Go(func() {
			err := t.pruneOn(ctx, m)
			// That a machine is not reachable, the refresh says. One that did not finish in time may answer all but its Docker.
			if err != nil && (!errors.Is(err, machine.ErrNotReachable) || errors.Is(err, context.DeadlineExceeded)) {
				where := "this machine"
				if m != "" {
					where = "machine " + m
				}
				t.warn("no base or volume of containers is removed on %s: %v", where, err)
			}
		})
	}
	all.Wait()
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
// whole nix store, and hands it the machine's place, so that no preparation runs beside it. While something has the place, or is about to, the times go on and nothing is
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
	if busy {
		release()
	} else {
		defer release()
	}
	if busy && now.removal() {
		return nil // its Docker may be slow to answer meanwhile
	}
	unused, err := t.unusedContained(ctx, m, c)
	if err != nil {
		return err
	}
	since, due := t.expired(t.unusedOn(m), unused)
	if err := write(t.unusedOn(m), since); err != nil {
		return err
	}
	if busy || len(due) == 0 {
		return nil
	}
	maps.DeleteFunc(since, func(name string, _ time.Time) bool { return !slices.Contains(due, name) })
	if err := at.set(running{Since: t.Now(), Auto: true, Starting: true, Removes: since}); err != nil {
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
// did for the next Tend to tell. went is whether something went. It starts on none once it has run for removing: the next Tend finds the rest. It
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
	c, err := k.Containers(m)
	if c == nil || err != nil {
		return false, err
	}
	on := ""
	if m != "" {
		on = m + ":"
	}
	var did outcome
	for _, name := range slices.Sorted(maps.Keys(r.Removes)) {
		if ctx.Err() != nil || k.Now().Sub(start) >= removing {
			break
		}
		failed := c.Remove(ctx, name)
		line := removedLine(on+name, r.Removes[name])
		if failed == nil {
			did.Removed = append(did.Removed, line)
		} else {
			line, _, _ = strings.Cut(fmt.Sprintf("%s%s, unused, is not removed: %v", on, name, failed), "\n")
			did.Warnings = append(did.Warnings, line)
		}
		say(line)
		if err := write(filepath.Join(k.outcomes(), filepath.Base(p.at)+".json"), did); err != nil {
			return len(did.Removed) > 0, err
		}
		if errors.Is(failed, machine.ErrNotReachable) || errors.Is(failed, context.DeadlineExceeded) {
			break // the rest would wait as long
		}
	}
	return len(did.Removed) > 0, ctx.Err()
}

// unusedContained is the bases and volumes on machine m that no run can start from any more and no container uses. An err is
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
	var out []string
	for _, name := range slices.Concat(stock.Bases, stock.Volumes) {
		if keep[name] {
			continue
		}
		used := false
		if err := c.Look(ctx, func(ctx context.Context, s container.Store) (err error) {
			used, err = s.InUse(ctx, name)
			return err
		}); err != nil {
			return nil, err
		}
		if !used {
			out = append(out, name)
		}
	}
	return out, nil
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
