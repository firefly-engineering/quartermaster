package tick

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/firefly-engineering/quartermaster/bosun/internal/config"
	"github.com/firefly-engineering/quartermaster/bosun/internal/events"
)

const (
	// renewEvery is how often a tick that is still running renews again: its launches may each take longer than
	// a token has left.
	renewEvery = 5 * time.Minute
	// renewWithin is what the time between two full ticks must be under: playpen-minter-agy gives the token it
	// has until 10 minutes of its life are left, and one minute is for what a tick does after its last renewal
	// and for a timer that fires late (docs/bosun.md, "Tokens on other machines").
	renewWithin = 9 * time.Minute
)

// startRenewing has the worklog renew the tokens of the live runs on other machines (docs/bosun.md, "Tokens on other
// machines"), now and every renewEvery until r.finish, beside the passes, and once more there. It comes before anything that reads
// GitHub or can fail the tick, and no budget holds it: a token that is not renewed in time stops its agent.
// Only r.finish touches what the passes share, the output and the events.
func (r *run) startRenewing(ctx context.Context) {
	r.renewed = func() error { return nil }
	wl, err := r.worklog()
	if err != nil {
		return // the passes say it
	}
	got, err := wl.Renew(ctx)
	done := make(chan struct{})
	var again sync.WaitGroup
	again.Go(func() {
		for {
			select {
			case <-done:
				return
			case <-ctx.Done():
				return
			case <-time.After(renewEvery):
				got, err = wl.Renew(ctx)
			}
		}
	})
	r.renewed = func() error {
		close(done)
		again.Wait() // one under way ends by itself: cut short, it could leave a token half replaced
		// The next tick is counted from the end of this one, and the last renewal may be renewEvery old.
		if ctx.Err() == nil {
			got, err = wl.Renew(ctx)
		}
		if err != nil {
			return err
		}
		// What the last one left due is what holds now. A machine's runs that could not be served are one event,
		// closed once a tick ends with none; each is tried again by the next.
		raised := map[string]bool{}
		for _, f := range got.Failed {
			_, _ = fmt.Fprintf(r.out, "bosun: renew: the tokens of %s on machine %s: %s\n", f.Item, f.Machine, f.Reason)
			if !raised[f.Machine] {
				raised[f.Machine] = true
				r.ev.Raise(events.MachineRenewalFailed(f.Machine, f.Item, f.Reason))
			}
		}
		r.ev.SettleAll(events.MachineRenewal)
		return nil
	}
}

// finish ends the renewals with a last one, and writes the tick's events. Every way out of a tick that started renewing
// takes it, once.
func (r *run) finish(ctx context.Context) error {
	return errors.Join(r.renewed(), r.flushEvents(ctx, r.ev))
}

// checkGap raises the event of a config whose full ticks are too far apart for the runs that its projects may have
// on other machines, and closes it once they are not. The timer's own interval is known by what [pace] probe, or with
// no [pace] [backoff] tick, says of it; one that nothing states is not judged.
func (r *run) checkGap() {
	if !hasPass(r.cfg) {
		return // the worklog was not asked where the projects' runs go
	}
	var gap time.Duration
	if r.cfg.Pace != nil {
		gap = r.cfg.Pace.Gap()
	} else if r.cfg.Backoff.Tick != "" {
		gap, _ = r.cfg.Backoff.Durations()
	}
	away := projectsWith(r.cfg.Projects, func(p config.Project) bool { return p.Elsewhere })
	switch {
	case gap >= renewWithin && len(away) > 0:
		r.ev.Raise(events.RenewalTooSlow(gap, renewWithin, slices.Min(away)))
	case !r.unlisted: // else a project that is not known may have one
		r.ev.Clear(events.RenewalGap, "")
	}
}
