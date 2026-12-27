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
// A project that does not name it is refused, unless an open run of it was claimed there, and an owner whose table does is told of, as its projects
// are not listed. Not a tool: it takes minutes. An interrupt stops it and removes what is half made.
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
	if in, _ := cfg.EnvironmentOf(repo); err == nil && repo != "" && in != name {
		// A run claimed there before its project moved still starts its later agents there.
		open, listErr := deps(cfg, h).OpenRunIn(repo, name)
		if !open {
			err = errors.Join(fmt.Errorf("no run of %s would use it: its environment is %q, not %q, and no open run of it was claimed there", repo, in, name), listErr)
		}
	}
	if err == nil {
		say := func(line string) { _, _ = fmt.Fprintln(stdout, line) }
		err = v.Build(ctx, repo, say)
		if repo == "" && err == nil {
			var errs []error // one project's failure stops no other's template
			for _, r := range slices.Sorted(maps.Keys(cfg.Projects.Repos)) {
				if in, _ := cfg.EnvironmentOf(r); in == name && ctx.Err() == nil {
					errs = append(errs, v.Template(ctx, r, say))
				}
			}
			err = errors.Join(append(errs, ctx.Err())...)
		}
		for _, owner := range slices.Sorted(maps.Keys(cfg.Projects.Wildcards)) {
			if repo == "" && cfg.Projects.Wildcards[owner].Environment == name {
				say(fmt.Sprintf("projects.%q names it too: a project of %s with no table of its own is not prepared: run `worklog environment prepare %s %s/<repo>` for each", owner+"/*", owner, name, owner))
			}
		}
	}
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "worklog environment prepare:", err)
		return 1
	}
	return 0
}
