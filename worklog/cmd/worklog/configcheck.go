package main

import (
	"flag"
	"fmt"
	"io"

	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/dispatch"
	"github.com/firefly-engineering/quartermaster/worklog/internal/hosttools"
	"github.com/firefly-engineering/quartermaster/worklog/internal/sandbox"
)

// configVerb is `worklog config check [--config <file>]`: it loads the configuration as every
// other verb does, prints nothing but a line per deprecated key and exits 0 when it loads, and
// prints the loader's error, or what a dispatch would refuse of its environments, and exits 1
// otherwise. It touches no vault, state directory, checkout or program on PATH.
func configVerb(args []string, stderr io.Writer, h host) int {
	if len(args) == 0 || args[0] != "check" {
		return usage(stderr)
	}
	fs := flag.NewFlagSet("config check", flag.ContinueOnError)
	fs.SetOutput(stderr)
	cfgFile := fs.String("config", "", "the config file, instead of the default one")
	if err := fs.Parse(args[1:]); err != nil || fs.NArg() != 0 {
		return usage(stderr)
	}
	cfg, err := config.Load(config.Options{
		Home:        h.home,
		DefaultPath: defaultConfigPath(h.getenv, h.home),
		Config:      absolute(*cfgFile, h.cwd),
		NoCheckouts: true,
	})
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "worklog config check:", err)
		return 1
	}
	// What a dispatch would refuse is refused here; only what an environment allows is asked of it,
	// so its programs are not looked for.
	envs := sandbox.Environments(cfg, hosttools.Tools{}, func(string) sandbox.Paths { return sandbox.Paths{} })
	if errs := dispatch.CheckEnvironments(cfg, envs); len(errs) > 0 {
		for _, err := range errs {
			_, _ = fmt.Fprintln(stderr, "worklog config check:", err)
		}
		return 1
	}
	for _, w := range cfg.Warnings {
		_, _ = fmt.Fprintln(stderr, "worklog config check: warning:", w)
	}
	return 0
}
