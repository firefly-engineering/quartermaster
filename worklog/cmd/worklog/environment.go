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
	"strings"
	"syscall"

	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/dispatch"
	"github.com/firefly-engineering/quartermaster/worklog/internal/environment"
	"github.com/firefly-engineering/quartermaster/worklog/internal/vm"
)

// environmentVerb is `worklog environment prepare [--config <file>] [--from-scratch] <name> [<owner/repo>]` (spec
// §9.2): it builds what the runs of the vm environment called name start from, its base and the
// template of the project, or of every project the config lists that names it, and prints what it did.
// A project that does not name it is refused, unless an open run of it was claimed there, and an owner whose table does is told of, as its projects
// are not listed, and so is the default environment when it is that one. Not a tool: it takes minutes. An interrupt stops it and removes what is half made.
// With `--from-scratch` neither is made from the one before it, and one that is there is made anew.
//
// With `--machine <machine> <owner/repo>` it builds what the project's runs in a playpen on that machine, another
// than this one, start from (prepareMachine).
func environmentVerb(args []string, stdout, stderr io.Writer, h host) int {
	if len(args) == 0 || args[0] != "prepare" {
		return usage(stderr)
	}
	fs := flag.NewFlagSet("environment prepare", flag.ContinueOnError)
	fs.SetOutput(stderr)
	cfgFile := fs.String("config", "", "the config file, instead of the default one")
	on := fs.String("machine", "", "the machine whose playpens to prepare for the project")
	scratch := fs.Bool("from-scratch", false, "make the base and the templates from nothing, whatever is there")
	if err := fs.Parse(args[1:]); err != nil || fs.NArg() < 1 || fs.NArg() > 2 || *on != "" && (fs.NArg() != 1 || *scratch) {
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
	// fetch brings a project's trunk up to date before it is read, when the config says so.
	fetch := func(repo string) {
		if why := dispatch.FetchTrunk(ctx, cfg, hostTools(cfg, h), repo, 0); why != "" {
			_, _ = fmt.Fprintln(stderr, "worklog environment prepare: warning:", why)
		}
	}
	if *on != "" {
		if err == nil {
			err = prepareMachine(ctx, cfg, h, *on, fs.Arg(0), fetch, func(line string) { _, _ = fmt.Fprintln(stdout, line) })
		}
		if err != nil {
			_, _ = fmt.Fprintln(stderr, "worklog environment prepare:", err)
			return 1
		}
		return 0
	}
	var v vm.VM
	if err == nil {
		v, err = vm.New(cfg, name, vmPaths(h, hostTools(cfg, h)))
	}
	if *scratch {
		v = v.FromScratch()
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
		if repo != "" {
			fetch(repo)
		}
		err = v.Build(ctx, repo, say)
		if repo == "" && err == nil {
			var errs []error // one project's failure stops no other's template
			for _, r := range slices.Sorted(maps.Keys(cfg.Projects.Repos)) {
				if in, _ := cfg.EnvironmentOf(r); in == name && ctx.Err() == nil {
					fetch(r)
					errs = append(errs, v.Template(ctx, r, say))
				}
			}
			err = errors.Join(append(errs, ctx.Err())...)
		}
		if in, _ := cfg.EnvironmentOf(config.AnyRepo); repo == "" && in == name {
			say(fmt.Sprintf("projects.environment is %s: a project that takes it with no table of its own is not prepared: run `worklog environment prepare %s <owner>/<repo>` for each", name, name))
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

// prepareMachine builds the devshell of project repo on the machine called name, for its runs in a playpen
// there. Which playpen follows from the project, as at a dispatch. A project whose new runs never go to one there is
// refused, unless an open run of it is in one.
// fetch is told repo before its trunk is read.
func prepareMachine(ctx context.Context, cfg config.Config, h host, name, repo string, fetch, say func(string)) error {
	if _, ok := cfg.Machine[name]; !ok {
		return fmt.Errorf("the configuration has no [machine.%s]", name)
	}
	if !cfg.Elsewhere(name) {
		return fmt.Errorf("machine %q is this one, where a launch makes what a playpen lacks: there is nothing to prepare", name)
	}
	if owner, project, ok := strings.Cut(repo, "/"); !ok || owner == "" || project == "" || strings.Contains(project, "/") {
		return fmt.Errorf("%q is no project: want <owner/repo>", repo)
	}
	d := deps(cfg, h)
	isolations := cfg.Isolations(repo)
	if !slices.Contains(cfg.Pool(repo), name) || isolations != nil && !slices.Contains(isolations, config.KindPlaypen) {
		if open, err := d.OpenRunOn(repo, name); !open {
			return errors.Join(fmt.Errorf("no run of %s would use it: its runs go to no playpen on machine %q, and no open run of it is in one there", repo, name), err)
		}
	}
	env, err := d.Environment.For(environment.Placed{Checkout: environment.Checkout{Repo: repo}, Claimed: cfg.ClaimOf(repo, config.KindPlaypen), Machine: name})
	if err != nil {
		return err
	}
	p, ok := env.(environment.Preparer)
	if !ok {
		return fmt.Errorf("the environment of %s on machine %q is not one to prepare", repo, name)
	}
	fetch(repo)
	return p.PrepareFor(ctx, repo, say)
}
