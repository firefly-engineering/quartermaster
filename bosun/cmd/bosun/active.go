package main

import (
	"context"
	"fmt"
	"io"
	"maps"
	"slices"

	"github.com/firefly-engineering/quartermaster/bosun/internal/config"
)

// withoutInactive is cfg without the projects the developer switched off in the vault's
// Projects.md (docs/bosun.md, Active projects), so no pass dispatches, unblocks or merges
// for them. It asks the worklog, through `worklog note active`, which also adds the projects
// cfg declares that Projects.md lacks, ticked. Each project it leaves out is said once on out.
// bosun.toml stays the allow-list: a project cfg does not declare is never added. A config
// with no project that has a dispatch or an auto_merge table, the only passes, asks nothing.
func withoutInactive(ctx context.Context, cfg config.Config, out io.Writer, h host) (config.Config, error) {
	if !slices.ContainsFunc(slices.Collect(maps.Values(cfg.Projects)), func(p config.Project) bool { return p.Dispatch != nil || p.AutoMerge != nil }) {
		return cfg, nil
	}
	wl, err := worklogClient(cfg, h)
	if err != nil {
		return cfg, err
	}
	inactive, err := wl.Active(ctx, slices.Sorted(maps.Keys(cfg.Projects)))
	if err != nil {
		return cfg, err
	}
	cfg, dropped := cfg.Without(inactive)
	for _, repo := range dropped {
		if _, err := fmt.Fprintf(out, "bosun: %s is inactive in Projects.md: skipped\n", repo); err != nil {
			return cfg, err
		}
	}
	return cfg, nil
}
