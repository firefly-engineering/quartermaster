package tick

import (
	"context"
	"fmt"

	"github.com/firefly-engineering/quartermaster/bosun/internal/events"
)

// renew has the worklog renew the tokens of the live runs on other machines (docs/bosun.md, "Tokens on other
// machines"). It comes before anything that reads GitHub or can fail the tick, and no budget holds it: a token that is not
// renewed in time stops its agent. A machine's runs that could not be served are one event, closed once
// a tick has none; each is tried again by the next tick.
func (r *run) renew(ctx context.Context) error {
	wl, err := r.worklog()
	if err != nil {
		return nil // the passes say it
	}
	got, err := wl.Renew(ctx)
	if err != nil {
		return err
	}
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
