package tick

import (
	"context"

	"github.com/firefly-engineering/quartermaster/bosun/internal/pulse"
)

// pulseStep is the tick's last step (docs/bosun.md, The pulse): after the passes and their
// events are written, it has the worklog rewrite the dashboard's pulse block. With no project
// that has a pass, no pass ran and there is no worklog to look up.
func (r *run) pulseStep(ctx context.Context, budgets pulse.Budgets) error {
	cfg := r.cfg
	if !hasPass(cfg) {
		return nil
	}
	wl, err := r.worklog()
	if err != nil {
		return err
	}
	p := pulse.Pass{Notes: wl, Budgets: budgets, Out: r.out}
	if cfg.Dispatch != nil {
		p.Cap = cfg.Dispatch.Max
	}
	return p.Run(ctx)
}
