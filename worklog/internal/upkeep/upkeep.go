// Package upkeep prepares what runs start from and removes what none can use, with nobody asking (ADR 0036):
// the bases and templates of the vm environments, the volumes of the container ones, and the devshells of projects on other machines.
//
// [Keeper.Tend] is `worklog environment tend`, which each of bosun's ticks calls: of what work waits for, it starts
// at most one preparation on each machine, in a process of its own, and has the images and volumes removed that nothing has
// used for a time, a container's in a process of its own too. It waits for neither. [Keeper.Make] and [Keeper.Remove] are those processes, and
// [Keeper.ByHand] a preparation that the developer asked for. Each holds its machine's place (place.go), so there is never a second one there.
//
// tend.go decides, and contained.go what is removed of the containers', on every machine; place.go keeps, in files of
// Keeper.Dir, what runs on each machine and what failed. What an image is, and how one is made and deleted, is package
// vm's, package container's and package sandbox's to know.
package upkeep

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/firefly-engineering/quartermaster/internal/vocab"
	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/environment"
	"github.com/firefly-engineering/quartermaster/worklog/internal/filelock"
	"github.com/firefly-engineering/quartermaster/worklog/internal/vm"
)

// Keeper is the upkeep of a configuration's images.
type Keeper struct {
	Config config.Config
	VM     vm.Paths
	// Elsewhere is what prepares project repo on the configured machine, another than this one.
	Elsewhere func(repo, machine string) (environment.Preparer, error)
	// Contained is what prepares project repo in the environment of kind container called name, on machine, "" for this one.
	Contained func(repo, name, machine string) (environment.Preparer, error)
	// Containers is what the containers of machine, "" for this one, start from; nil when there never was any.
	Containers func(machine string) (Containers, error)
	// OpenRunIn reports whether an open run of project repo was claimed in the environment called name.
	OpenRunIn func(repo, name string) (bool, error)
	Dir       string                 // its own state, "" when there is nowhere for one
	Free      func() (uint64, error) // the bytes free on the disk of the vms
	// Start starts Make of u in a process that outlives this one, and writes to the file log.
	Start func(u vocab.Unprepared, log string) error
	// StartRemoval starts Remove on machine, "" for this one, likewise.
	StartRemoval func(machine, log string) error
	// Afresh is the Keeper of the configuration as it is when called, for a removal, which goes on for minutes; nil for this one still.
	Afresh func() (Keeper, error)
	Now    func() time.Time
}

const (
	// longest is how long a preparation that nobody watches may take: a hung one would keep its machine's place
	// for good. A devshell built from source takes hours.
	longest = 6 * time.Hour
	// removing is how long a removal goes on to the next thing: a preparation that work waits for may wait for it.
	removing = 10 * time.Minute
	// looking bounds all the looks at one machine's Docker that say what is unused, however many projects have volumes there: bosun's
	// pass lock is held for a tick's.
	looking = 5 * time.Minute
	// handover is how long a process that Tend started has to take its machine's place.
	handover = time.Minute
)

// Make prepares u, what Tend started it for, saying each thing it does, and keeps how it ended for the next Tend.
// It does nothing when another preparation took the machine's place meanwhile.
func (k Keeper) Make(ctx context.Context, u vocab.Unprepared, say func(line string)) error {
	wait, stop := context.WithTimeout(ctx, handover/2) // the Tend that started it may hold the place still
	defer stop()
	p := k.place(u.Machine)
	release, err := p.take(wait)
	if err != nil {
		if ctx.Err() == nil && errors.Is(err, context.DeadlineExceeded) {
			say("another preparation runs already")
			return nil
		}
		return err
	}
	defer release()
	was, ok := p.get()
	if ok && !was.Starting { // else it is what Tend wrote for this process
		if err := k.died(p); err != nil {
			return err
		}
	}
	name, _, err := k.image(ctx, u, nil)
	if err != nil && was.Starting && was.Unprepared == u {
		name = was.Name // the look may give none, and Tend finds the failure by the name it knew
	}
	if err := p.set(running{Unprepared: u, Name: name, Since: k.Now(), Auto: true}); err != nil {
		return err
	}
	if err == nil {
		ctx, stop := context.WithTimeout(ctx, longest)
		defer stop()
		err = k.prepare(ctx, u, say)
	}
	if err != nil {
		err = errors.Join(err, k.fail(name, err.Error()))
	} else {
		err = k.forget(name)
	}
	return errors.Join(err, p.clear())
}

// ByHand runs do, which prepares u, once no other preparation runs on its machine. With [prepare] auto off none runs
// but those by hand, which wait for one another where they make the same thing, and it only runs do.
func (k Keeper) ByHand(ctx context.Context, u vocab.Unprepared, say func(line string), do func() error) error {
	if k.Dir == "" || !k.Config.Prepare.Auto {
		return do()
	}
	p := k.place(u.Machine)
	release, err := p.try()
	if errors.Is(err, filelock.ErrHeld) {
		r, _ := p.get()
		say("waiting for " + r.what() + " to end")
		release, err = p.take(ctx)
	}
	if err != nil {
		return err
	}
	defer release()
	if err := k.died(p); err != nil {
		return err
	}
	r := running{Unprepared: u, Since: k.Now()}
	if err := p.set(r); err != nil {
		return err
	}
	r.Name, _, _ = k.image(ctx, u, nil) // for a Tend to tell it by; do says what is wrong
	if err := p.set(r); err != nil {
		return err
	}
	return errors.Join(do(), p.clear())
}

// preparer is what prepares u, nil when package vm does.
func (k Keeper) preparer(u vocab.Unprepared) (environment.Preparer, error) {
	switch {
	case u.Machine != "":
		return k.Elsewhere(u.Repo, u.Machine)
	case k.Config.Environment[u.Environment].Kind == config.KindContainer:
		return k.Contained(u.Repo, u.Environment, "")
	}
	return nil, nil
}

// image is the name of the image that u is, and whether it is ready; stock is what there is, nil for not looked
// at, and then none of this machine's is.
func (k Keeper) image(ctx context.Context, u vocab.Unprepared, stock *vm.Stock) (name string, ready bool, err error) {
	if p, err := k.preparer(u); p != nil || err != nil {
		if err != nil {
			return "", false, err
		}
		name, ready, err = p.Prepared(ctx, u.Repo)
		if name != "" && u.Machine != "" {
			name = u.Machine + ":" + name
		}
		return name, ready, err
	}
	v, err := vm.New(k.Config, u.Environment, k.VM)
	if err != nil {
		return "", false, err
	}
	if stock == nil {
		stock = &vm.Stock{}
	}
	return v.Image(ctx, *stock, u.Repo)
}

// before is the image in stock that u, one of this machine's that is not ready, would be made from, "" for none.
func (k Keeper) before(u vocab.Unprepared, stock vm.Stock) (string, error) {
	v, err := vm.New(k.Config, u.Environment, k.VM)
	if err != nil {
		return "", err
	}
	return v.Before(stock, u.Repo)
}

func (k Keeper) prepare(ctx context.Context, u vocab.Unprepared, say func(string)) error {
	if p, err := k.preparer(u); p != nil || err != nil {
		if err != nil {
			return err
		}
		return p.PrepareFor(ctx, u.Repo, say)
	}
	v, err := vm.New(k.Config, u.Environment, k.VM)
	if err != nil {
		return err
	}
	if err := v.Make(ctx, u.Repo, say); err != nil {
		return fmt.Errorf("%s: %w", u.What(), err)
	}
	return nil
}
