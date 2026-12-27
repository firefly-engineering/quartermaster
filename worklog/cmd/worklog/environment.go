package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"os"
	"os/signal"
	"slices"
	"syscall"

	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/vm"
)

// environmentVerb is `worklog environment prepare [--config <file>] <name> [<owner/repo>]` (spec
// §9.2): it builds what the runs of the vm environment called name start from, its base and the
// template of the project, or of every project the config lists that names it, and prints what it did.
// Not a tool: it takes minutes. An interrupt stops it and removes what is half made.
func environmentVerb(args []string, stdout, stderr io.Writer, h host) int {
	if len(args) == 0 || args[0] != "prepare" {
		return usage(stderr)
	}
	fs := flag.NewFlagSet("environment prepare", flag.ContinueOnError)
	fs.SetOutput(stderr)
	cfgFile := fs.String("config", "", "the config file, instead of the default one")
	if err := fs.Parse(args[1:]); err != nil || fs.NArg() < 1 || fs.NArg() > 2 {
		return usage(stderr)
	}
	name, repo := fs.Arg(0), fs.Arg(1)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	defer stop()
	cfg, err := config.Load(config.Options{
		Home:        h.home,
		DefaultPath: defaultConfigPath(h.getenv, h.home),
		Config:      absolute(*cfgFile, h.cwd),
		NoCheckouts: true,
	})
	var v vm.VM
	if err == nil {
		v, err = vm.New(cfg, name, vmPaths(h, hostTools(h)))
	}
	if err == nil {
		repos := []string{repo}
		if repo == "" {
			for _, r := range slices.Sorted(maps.Keys(cfg.Projects.Repos)) {
				if in, _ := cfg.EnvironmentOf(r); in == name {
					repos = append(repos, r)
				}
			}
		}
		var errs []error // one project's failure stops no other's template
		for _, r := range repos {
			if err := v.Build(ctx, r, func(line string) { _, _ = fmt.Fprintln(stdout, line) }); err != nil {
				errs = append(errs, err)
				if r == "" || ctx.Err() != nil {
					break // no base, or interrupted
				}
			}
		}
		err = errors.Join(errs...)
	}
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "worklog environment prepare:", err)
		return 1
	}
	return 0
}
