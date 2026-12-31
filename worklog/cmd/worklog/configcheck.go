package main

import (
	"cmp"
	"flag"
	"fmt"
	"io"
	"os"
	"slices"
	"strconv"
	"strings"

	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/dispatch"
	"github.com/firefly-engineering/quartermaster/worklog/internal/hosttools"
	"github.com/firefly-engineering/quartermaster/worklog/internal/sandbox"
	"github.com/firefly-engineering/quartermaster/worklog/internal/vm"
)

// configVerb is `worklog config check [--config <file>] [--file-only]`: it loads the configuration as every
// other verb does, prints nothing but a line per deprecated key, one for each harness and playpen that another
// machine would look up by its name (config.Config.ByNameElsewhere), one for each such key of a machine that nothing reads
// (config.Config.UnreadElsewhere), one for each machine where a project's needs
// cost it the boundary it prefers, one for each project whose identity has its fresh dispatches refused, and
// one for a file that does not state its surfaces, and exits 0 when it loads, and
// prints the loader's error, or what a dispatch would refuse of its environments, and exits 1
// otherwise. It touches no vault, state directory, checkout or program on PATH. It also looks, unless
// --file-only is given, for the login and the signing key of each identity a project names: the home-manager module
// checks the file where it is built, which has none of the host's files.
func configVerb(args []string, stderr io.Writer, h host) int {
	if len(args) == 0 || args[0] != "check" {
		return usage(stderr)
	}
	fs := flag.NewFlagSet("config check", flag.ContinueOnError)
	fs.SetOutput(stderr)
	cfgFile := fs.String("config", "", "the config file, instead of the default one")
	fileOnly := fs.Bool("file-only", false, "check the file alone, and not the gh login and signing key of each identity")
	if err := fs.Parse(args[1:]); err != nil || fs.NArg() != 0 {
		return usage(stderr)
	}
	opts := config.Options{
		Home:        h.home,
		DefaultPath: defaultConfigPath(h.getenv, h.home),
		Config:      absolute(*cfgFile, h.cwd),
		NoCheckouts: true,
	}
	cfg, err := config.Load(opts)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "worklog config check:", err)
		return 1
	}
	// What a dispatch would refuse is refused here; only what an environment allows is asked of it,
	// so its programs are not looked for.
	envs := environments(cfg, hosttools.Tools{}, func(string) sandbox.Paths { return sandbox.Paths{} }, vm.Paths{}, nil, "")
	errs := dispatch.CheckEnvironments(cfg, envs)
	if !*fileOnly {
		errs = append(errs, cfg.CheckIdentities()...)
	}
	if len(errs) > 0 {
		for _, err := range errs {
			_, _ = fmt.Fprintln(stderr, "worklog config check:", err)
		}
		return 1
	}
	for _, w := range slices.Concat(cfg.Warnings, cfg.ByNameElsewhere(), cfg.UnreadElsewhere(), dispatch.Bare(cfg, envs), dispatch.Refused(cfg, envs)) {
		_, _ = fmt.Fprintln(stderr, "worklog config check: warning:", w)
	}
	if cfg.Dashboard.Surfaces == nil {
		// With no file there is nothing to add the key to.
		if _, err := os.Stat(cmp.Or(opts.Config, opts.DefaultPath)); err == nil {
			var on []string
			for _, s := range config.Unstated() {
				on = append(on, strconv.Quote(string(s)))
			}
			_, _ = fmt.Fprintf(stderr, "worklog config check: notice: no key says which surfaces are on, so the two from before it are:"+
				" [dashboard] surfaces = [%s] states that, and leaving one out turns it off\n", strings.Join(on, ", "))
		}
	}
	return 0
}
