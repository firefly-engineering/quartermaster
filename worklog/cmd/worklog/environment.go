package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/firefly-engineering/quartermaster/internal/command"
	"github.com/firefly-engineering/quartermaster/internal/vocab"
	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/dispatch"
	"github.com/firefly-engineering/quartermaster/worklog/internal/environment"
	"github.com/firefly-engineering/quartermaster/worklog/internal/sandbox"
	"github.com/firefly-engineering/quartermaster/worklog/internal/tools"
	"github.com/firefly-engineering/quartermaster/worklog/internal/upkeep"
	"github.com/firefly-engineering/quartermaster/worklog/internal/vm"
)

// environmentVerb is `worklog environment prepare` (prepareVerb), `worklog environment tend` (tendVerb) and what the latter starts,
// `worklog environment remove-unused` (removeVerb).
func environmentVerb(args []string, stdout, stderr io.Writer, h host) int {
	if len(args) > 0 {
		switch args[0] {
		case "prepare":
			return prepareVerb(args[1:], stdout, stderr, h)
		case "tend":
			return tendVerb(args[1:], stdout, stderr, h)
		case "remove-unused":
			return removeVerb(args[1:], stdout, stderr, h)
		}
	}
	return usage(stderr)
}

// tendVerb is `worklog environment tend [--config <file>] [<json input>]`, which bosun's every tick calls (ADR 0036):
// upkeep.Keeper.Tend, given a vocab.Tend and printing a vocab.Tended.
func tendVerb(args []string, stdout, stderr io.Writer, h host) int {
	cfg, rest, err := configFlags("environment tend", args, stderr, h)
	if errors.Is(err, errUsage) || err == nil && len(rest) > 1 {
		return usage(stderr)
	}
	var in vocab.Tend
	if err == nil && len(rest) == 1 {
		err = json.Unmarshal([]byte(rest[0]), &in)
	}
	if err == nil {
		var out vocab.Tended
		if out, err = keeper(cfg, h, deps(cfg, h)).Tend(context.Background(), in); err == nil {
			err = json.NewEncoder(stdout).Encode(out)
		}
	}
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "worklog environment tend:", err)
		return 1
	}
	return 0
}

// removeVerb is `worklog environment remove-unused [--config <file>] [<machine>]`, which only a tend starts: upkeep.Keeper.Remove. It
// wakes bosun when something went, as work may wait for the machine; not after a failure alone, which is not tried again at once.
func removeVerb(args []string, stdout, stderr io.Writer, h host) int {
	flags := flag.NewFlagSet("environment remove-unused", flag.ContinueOnError)
	flags.SetOutput(stderr)
	cfgFile := flags.String("config", "", "the config file, instead of the default one")
	if err := flags.Parse(args); err != nil || flags.NArg() > 1 {
		return usage(stderr)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	defer stop()
	load := func() (config.Config, error) {
		return config.Load(config.Options{
			Home:        h.home,
			DefaultPath: defaultConfigPath(h.getenv, h.home),
			Config:      absolute(*cfgFile, h.cwd),
			NoCheckouts: true,
		})
	}
	cfg, err := load()
	if err == nil {
		k := keeper(cfg, h, deps(cfg, h))
		k.Afresh = func() (upkeep.Keeper, error) {
			cfg, err := load()
			if err != nil {
				return upkeep.Keeper{}, err
			}
			return keeper(cfg, h, deps(cfg, h)), nil
		}
		var went bool
		went, err = k.Remove(ctx, flags.Arg(0), func(line string) { _, _ = fmt.Fprintln(stdout, line) })
		if went && h.wake != nil {
			h.wake.path, h.wake.dirty = cfg.Bosun.Wake, true
		}
	}
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "worklog environment remove-unused:", err)
		return 1
	}
	return 0
}

// keeper is the upkeep of cfg's images. What it starts is `worklog environment prepare --auto` and `worklog environment
// remove-unused`, each of which writes to a log of its own.
func keeper(cfg config.Config, h host, d tools.Deps) upkeep.Keeper {
	dir := stateDir(h, "quartermaster", "worklog", "upkeep")
	now := h.now
	if now == nil {
		now = time.Now
	}
	// start starts this executable on `environment <verb>`, with cfg's config file.
	start := func(log string, verb []string, args ...string) error {
		if h.exe == "" {
			return errors.New("cannot find this worklog executable to run")
		}
		all := append([]string{"environment"}, verb...)
		if cfg.Flags.Config != "" {
			all = append(all, "--config", cfg.Flags.Config)
		}
		_, err := command.Call{Path: h.exe, Dir: dir, Env: h.environ, Args: append(all, args...)}.Detach(log)
		return err
	}
	return upkeep.Keeper{Config: cfg, VM: vmPaths(h, d.Host), Dir: dir, Now: now, OpenRunIn: d.OpenRunIn,
		Contained: func(repo, name, machine string) (environment.Preparer, error) {
			return prepares(d, repo, name, machine)
		},
		Containers: func(machine string) (upkeep.Containers, error) {
			env, err := d.Environment.For(environment.Placed{Claimed: environment.BySandbox, Machine: machine})
			if err != nil {
				return nil, err
			}
			if c, ok := sandbox.ContainersOf(env); ok {
				return c, nil
			}
			return nil, nil
		},
		Elsewhere: func(repo, machine string) (environment.Preparer, error) { return preparer(cfg, d, repo, machine) },
		Free: func() (uint64, error) {
			free, err := freeBytes(cmp.Or(h.getenv("TART_HOME"), filepath.Join(h.home, ".tart")))
			if errors.Is(err, fs.ErrNotExist) {
				free, err = freeBytes(h.home)
			}
			return free, err
		},
		Start: func(u vocab.Unprepared, log string) error {
			var args []string
			if u.Machine != "" {
				args = append(args, "--machine", u.Machine)
			} else {
				args = append(args, u.Environment)
			}
			if u.Repo != "" {
				args = append(args, u.Repo)
			}
			return start(log, []string{"prepare", "--auto"}, args...)
		},
		StartRemoval: func(machine, log string) error {
			if machine == "" {
				return start(log, []string{"remove-unused"})
			}
			return start(log, []string{"remove-unused"}, machine)
		}}
}

// freeBytes is what this user may still write on the disk of the file at path.
func freeBytes(path string) (uint64, error) {
	var s syscall.Statfs_t
	if err := syscall.Statfs(path, &s); err != nil {
		return 0, err
	}
	return s.Bavail * uint64(s.Bsize), nil
}

// prepareVerb is `worklog environment prepare [--config <file>] [--from-scratch] <name> [<owner/repo>]` (spec
// §9.2): it builds what the runs of the vm or container environment called name start from on this machine, its base and the
// template or volume of the project, or of every project the config lists that names it, and prints what it did.
// A project that does not name it is refused, unless an open run of it was claimed there, and an owner whose table does is told of, as its projects
// are not listed, and so is the default environment when it is that one. Not a tool: it takes minutes. An interrupt stops it and removes what is half made.
// With `--from-scratch` neither is made from the one before it, and one that is there is made anew.
//
// With `--machine <machine> <owner/repo>` it builds what the project's runs in a playpen or a container on that machine, another
// than this one, start from (prepareMachine).
//
// Either waits for a preparation that runs already on the machine. `--auto` is for the one that Tend starts
// (upkeep.Keeper.Make): it makes the one thing named, the base with no project, and wakes bosun once it ends.
// It fetches no trunk, as the others do when the config says so: what it makes is what the tick named.
func prepareVerb(args []string, stdout, stderr io.Writer, h host) int {
	flags := flag.NewFlagSet("environment prepare", flag.ContinueOnError)
	flags.SetOutput(stderr)
	cfgFile := flags.String("config", "", "the config file, instead of the default one")
	on := flags.String("machine", "", "the machine whose playpens and containers to prepare for the project")
	auto := flags.Bool("auto", false, "a tick of bosun's started this: do nothing when another preparation runs")
	scratch := flags.Bool("from-scratch", false, "make the base and the templates from nothing, whatever is there")
	if err := flags.Parse(args); err != nil || flags.NArg() < 1 || flags.NArg() > 2 || *on != "" && (flags.NArg() != 1 || *scratch) || *auto && *scratch {
		return usage(stderr)
	}
	name, repo := flags.Arg(0), flags.Arg(1)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	defer stop()
	cfg, err := config.Load(config.Options{
		Home:        h.home,
		DefaultPath: defaultConfigPath(h.getenv, h.home),
		Config:      absolute(*cfgFile, h.cwd),
		NoCheckouts: true,
	})
	say := func(line string) { _, _ = fmt.Fprintln(stdout, line) }
	if *auto {
		if err == nil {
			u := vocab.Unprepared{Environment: name, Repo: repo}
			if *on != "" {
				u = vocab.Unprepared{Machine: *on, Repo: flags.Arg(0)}
			}
			if h.wake != nil {
				h.wake.path, h.wake.dirty = cfg.Bosun.Wake, true
			}
			err = keeper(cfg, h, deps(cfg, h)).Make(ctx, u, say)
		}
		if err != nil {
			_, _ = fmt.Fprintln(stderr, "worklog environment prepare:", err)
			return 1
		}
		return 0
	}
	// fetch brings a project's trunk up to date before it is read, when the config says so.
	fetch := func(repo string) {
		if why := dispatch.FetchTrunk(ctx, cfg, hostTools(cfg, h), repo, 0); why != "" {
			_, _ = fmt.Fprintln(stderr, "worklog environment prepare: warning:", why)
		}
	}
	if *on != "" {
		if err == nil {
			err = prepareMachine(ctx, cfg, h, *on, flags.Arg(0), fetch, say)
		}
		if err != nil {
			_, _ = fmt.Fprintln(stderr, "worklog environment prepare:", err)
			return 1
		}
		return 0
	}
	var prep preparation
	if err == nil {
		prep, err = prepareHere(cfg, h, name, *scratch)
	}
	if in := cfg.EnvironmentsOf(repo); err == nil && repo != "" && !slices.Contains(in, name) {
		// A run claimed there before its project moved still starts its later agents there.
		open, listErr := deps(cfg, h).OpenRunIn(repo, name)
		if !open {
			err = errors.Join(fmt.Errorf("no run of %s would use it: its environment is %q, not %q, and no open run of it was claimed there", repo, strings.Join(in, ", "), name), listErr)
		}
	}
	if err == nil {
		err = keeper(cfg, h, deps(cfg, h)).ByHand(ctx, vocab.Unprepared{Environment: name, Repo: repo}, say, func() error {
			if repo != "" {
				fetch(repo)
			}
			err := prep.build(ctx, repo, say)
			if repo != "" || err != nil {
				return err
			}
			var errs []error // one project's failure stops no other's template
			for _, r := range slices.Sorted(maps.Keys(cfg.Projects.Repos)) {
				if slices.Contains(cfg.EnvironmentsOf(r), name) && ctx.Err() == nil {
					fetch(r)
					errs = append(errs, prep.project(ctx, r, say))
				}
			}
			return errors.Join(append(errs, ctx.Err())...)
		})
		if repo == "" && slices.Contains(cfg.EnvironmentsOf(config.AnyRepo), name) {
			say(fmt.Sprintf("projects.environment names %s: a project that takes it with no table of its own is not prepared: run `worklog environment prepare %s <owner>/<repo>` for each", name, name))
		}
		for _, owner := range slices.Sorted(maps.Keys(cfg.Projects.Wildcards)) {
			if repo == "" && slices.Contains(cfg.Projects.Wildcards[owner].Environment, name) {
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

// preparation makes what the runs of an environment of this machine start from.
type preparation struct {
	build   func(ctx context.Context, repo string, say func(string)) error // the base, and what is project repo's, unless it is ""
	project func(ctx context.Context, repo string, say func(string)) error // what is project repo's, its base being there
}

// prepareHere is how the environment called name, of kind vm or container, is prepared on this machine.
func prepareHere(cfg config.Config, h host, name string, scratch bool) (preparation, error) {
	if cfg.Environment[name].Kind != config.KindContainer {
		v, err := vm.New(cfg, name, vmPaths(h, hostTools(cfg, h)))
		if scratch {
			v = v.FromScratch()
		}
		return preparation{build: v.Build, project: v.Template}, err
	}
	main := cfg.MainMachine()
	switch {
	case scratch:
		return preparation{}, fmt.Errorf("environment %q is of kind %q: --from-scratch is for one of kind %q", name, config.KindContainer, config.KindVM)
	case main != "" && !cfg.Declares(main, config.KindContainer):
		return preparation{}, fmt.Errorf("machine %q, this one, does not declare %q: run `worklog environment prepare --machine <machine> <owner>/<repo>` for one that does", main, config.KindContainer)
	}
	p, err := prepares(deps(cfg, h), "", name, "")
	if err != nil {
		return preparation{}, err
	}
	return preparation{build: p.PrepareFor, project: p.PrepareFor}, nil // a volume is made with its base
}

// prepareMachine builds what the runs of project repo in a playpen or a container on the machine called name start
// from: its devshell, or a volume. Which follows from the project, as at a dispatch. A project whose new runs never go to one there is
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
	if !slices.Contains(cfg.Pool(repo), name) || isolations != nil && !slices.Contains(isolations, config.KindPlaypen) && !slices.Contains(isolations, config.KindContainer) {
		if open, err := d.OpenRunOn(repo, name); !open {
			return errors.Join(fmt.Errorf("no run of %s would use it: its runs go to no playpen or container on machine %q, and no open run of it is in one there", repo, name), err)
		}
	}
	p, err := preparer(cfg, d, repo, name)
	if err != nil {
		return err
	}
	return keeper(cfg, h, d).ByHand(ctx, vocab.Unprepared{Machine: name, Repo: repo}, say, func() error {
		fetch(repo)
		return p.PrepareFor(ctx, repo, say)
	})
}

// preparer is what prepares the machine called name, another than this one, for project repo: for each kind of boundary
// that its new runs may have there, and each container that an open one was claimed in. A refusal names the machine and
// not which of them it wants (vocab.Unprepared), so all are prepared.
func preparer(cfg config.Config, d tools.Deps, repo, name string) (environment.Preparer, error) {
	accepted := cfg.Isolations(repo)
	may := func(kind string) bool {
		return cfg.Declares(name, kind) && (accepted == nil || slices.Contains(accepted, kind))
	}
	claims, err := d.OpenClaimsOn(repo, name)
	if err != nil {
		return nil, err
	}
	if own := cfg.ClaimOf(repo, config.KindContainer); environment.Named(own) && may(config.KindContainer) && !slices.Contains(claims, own) {
		claims = append(claims, own)
	}
	if len(claims) == 0 || may(config.KindPlaypen) {
		claims = append(claims, cfg.ClaimOf(repo, config.KindPlaypen))
	}
	var all environment.Preparers
	for _, claimed := range claims {
		p, err := prepares(d, repo, claimed, name)
		if err != nil {
			return nil, err
		}
		all = append(all, p)
	}
	return all, nil
}

// prepares is what prepares the environment that claimed stands for on machine, "" for this one, for project repo.
func prepares(d tools.Deps, repo, claimed, machine string) (environment.Preparer, error) {
	env, err := d.Environment.For(environment.Placed{Checkout: environment.Checkout{Repo: repo}, Claimed: claimed, Machine: machine})
	if err != nil {
		return nil, err
	}
	p, ok := env.(environment.Preparer)
	if !ok {
		return nil, fmt.Errorf("the environment %q of %s is not one to prepare", claimed, repo)
	}
	return p, nil
}
