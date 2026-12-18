// Command bosun feeds agents and merges on a timer, one pass at a time (docs/bosun.md). It is
// the second tool of the quartermaster suite (ADR 0009, ADR 0015).
//
// main is the one place that reads the process's environment and home; it resolves the config
// and state paths and passes them down.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"

	"github.com/firefly-engineering/quartermaster/bosun/internal/automerge"
	"github.com/firefly-engineering/quartermaster/bosun/internal/config"
	"github.com/firefly-engineering/quartermaster/bosun/internal/pass"
	"github.com/firefly-engineering/quartermaster/bosun/internal/worklog"
	"github.com/firefly-engineering/quartermaster/internal/command"
)

var version = "dev"

// host is what main reads from the process, gathered once so tests can stand in for it.
type host struct {
	getenv   func(string) string
	home     string                       // "" when unknown
	environ  []string                     // the whole environment, which gh and the worklog run with
	lookPath func(string) (string, error) // finds an executable on PATH
}

func osHost() host {
	home, _ := os.UserHomeDir()
	return host{getenv: os.Getenv, home: home, environ: os.Environ(), lookPath: exec.LookPath}
}

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr, osHost()))
}

func usage(stderr io.Writer) int {
	_, _ = fmt.Fprintln(stderr, "usage: bosun version\n       bosun tick [--config <file>]")
	return 2
}

func run(args []string, stdout, stderr io.Writer, h host) int {
	if len(args) == 0 {
		return usage(stderr)
	}
	switch args[0] {
	case "version":
		if len(args) != 1 {
			return usage(stderr)
		}
		if _, err := fmt.Fprintln(stdout, version); err != nil {
			return 1
		}
		return 0
	case "tick":
		return tick(args[1:], stdout, stderr, h)
	}
	return usage(stderr)
}

// defaultConfigPath is the user file's default path: $XDG_CONFIG_HOME, else ~/.config, joined
// with quartermaster/bosun.toml. A relative XDG_CONFIG_HOME is ignored, as the XDG spec
// requires. It returns "" when neither base is known.
func defaultConfigPath(getenv func(string) string, home string) string {
	base := getenv("XDG_CONFIG_HOME")
	if !filepath.IsAbs(base) {
		if home == "" {
			return ""
		}
		base = filepath.Join(home, ".config")
	}
	return filepath.Join(base, "quartermaster", "bosun.toml")
}

// stateDir is bosun's state directory, ~/.local/share/quartermaster/bosun. It returns "" when
// the home is unknown.
func stateDir(home string) string {
	if home == "" {
		return ""
	}
	return filepath.Join(home, ".local", "share", "quartermaster", "bosun")
}

// tick runs one pass. It takes the pass lock first: a pass that finds another running says so
// and exits 0, since the timer will fire again.
func tick(args []string, stdout, stderr io.Writer, h host) int {
	fs := flag.NewFlagSet("tick", flag.ContinueOnError)
	fs.SetOutput(stderr)
	cfgFile := fs.String("config", "", "the config file, instead of the default one")
	if err := fs.Parse(args); err != nil {
		return 2 // the flag package has said why
	}
	if fs.NArg() != 0 {
		return usage(stderr)
	}
	if err := runTick(*cfgFile, stdout, h); err != nil {
		_, _ = fmt.Fprintln(stderr, "bosun tick:", err)
		return 1
	}
	return 0
}

func runTick(cfgFile string, stdout io.Writer, h host) error {
	if cfgFile != "" && !filepath.IsAbs(cfgFile) {
		return fmt.Errorf("--config %q is not an absolute path", cfgFile)
	}
	cfg, err := config.Load(config.Options{DefaultPath: defaultConfigPath(h.getenv, h.home), Config: cfgFile})
	if err != nil {
		return err
	}
	dir := stateDir(h.home)
	if dir == "" {
		return errors.New("no home directory: cannot place the state directory")
	}
	release, err := pass.Lock(filepath.Join(dir, "pass.lock"))
	if errors.Is(err, pass.ErrBusy) {
		_, err = fmt.Fprintln(stdout, "bosun: another pass is running; nothing to do")
		return err
	}
	if err != nil {
		return err
	}
	defer release()
	// The merge pass runs first (ADR 0015). The rest of the pass arrives with later tickets.
	return mergePass(context.Background(), cfg, stdout, h)
}

// mergePass runs the auto-merge pass for the projects whose config has a policy. With none, it
// looks up neither gh nor the worklog.
func mergePass(ctx context.Context, cfg config.Config, stdout io.Writer, h host) error {
	if !slices.ContainsFunc(slices.Collect(maps.Values(cfg.Projects)), func(p config.Project) bool { return p.AutoMerge != nil }) {
		return nil
	}
	gh, err := h.lookPath("gh")
	if err != nil {
		return fmt.Errorf("auto-merge: %w", err)
	}
	name := cfg.Worklog.Command
	if name == "" {
		name = config.WorklogCommand
	}
	wl := name
	if !filepath.IsAbs(wl) {
		if wl, err = h.lookPath(name); err != nil {
			return fmt.Errorf("auto-merge: worklog: %w", err)
		}
	}
	p := automerge.Pass{
		GitHub: automerge.NewGitHub(runner(gh, h.environ)),
		Notes:  worklog.New(runner(wl, h.environ), cfg.Worklog.Config),
		Out:    stdout,
	}
	return p.Run(ctx, cfg.Projects)
}

// runner runs the executable at path with env, as gh's and the worklog's callers want: standard
// output back, and what the command wrote on standard error in the error.
func runner(path string, env []string) func(context.Context, ...string) ([]byte, error) {
	return func(ctx context.Context, args ...string) ([]byte, error) {
		out, err := command.Run(ctx, path, "", env, args)
		if exit := (*command.ExitError)(nil); errors.As(err, &exit) {
			return nil, errors.New(exit.Message())
		}
		return out, err
	}
}
