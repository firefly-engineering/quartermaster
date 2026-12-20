package main

import (
	"context"
	"io"
	"maps"
	"slices"

	"github.com/firefly-engineering/quartermaster/bosun/internal/config"
	"github.com/firefly-engineering/quartermaster/bosun/internal/pulse"
)

// pulseStep is the tick's last step (docs/bosun.md, The pulse): after the passes and their
// events are written, it has the worklog rewrite the dashboard's pulse block. With no project
// that has a pass, no pass ran and there is no worklog to look up.
func pulseStep(ctx context.Context, cfg config.Config, stdout io.Writer, h host) error {
	if !slices.ContainsFunc(slices.Collect(maps.Values(cfg.Projects)), func(p config.Project) bool { return p.Dispatch != nil || p.AutoMerge != nil }) {
		return nil
	}
	wl, err := worklogClient(cfg, h)
	if err != nil {
		return err
	}
	meter := quotaMeter(cfg, h)
	p := pulse.Pass{Notes: wl, Budgets: meter, Out: stdout}
	if cfg.Dispatch != nil {
		p.Cap = cfg.Dispatch.Max
	}
	return p.Run(ctx)
}
