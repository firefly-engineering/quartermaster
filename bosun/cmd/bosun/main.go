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
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/firefly-engineering/quartermaster/bosun/internal/automerge"
	"github.com/firefly-engineering/quartermaster/bosun/internal/config"
	"github.com/firefly-engineering/quartermaster/bosun/internal/dispatch"
	"github.com/firefly-engineering/quartermaster/bosun/internal/pass"
	"github.com/firefly-engineering/quartermaster/bosun/internal/worklog"
	"github.com/firefly-engineering/quartermaster/internal/command"
	"github.com/firefly-engineering/quartermaster/internal/rex"
	"github.com/firefly-engineering/quartermaster/internal/tracker"
)

var version = "dev"

// host is what main reads from the process, gathered once so tests can stand in for it.
type host struct {
	getenv   func(string) string
	home     string                       // "" when unknown
	environ  []string                     // the whole environment, which gh and the worklog run with
	lookPath func(string) (string, error) // finds an executable on PATH
	linear   string                       // Linear's GraphQL endpoint
}

func osHost() host {
	home, _ := os.UserHomeDir()
	return host{getenv: os.Getenv, home: home, environ: os.Environ(), lookPath: exec.LookPath, linear: tracker.LinearEndpoint}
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
	// The merge pass runs first, then the dispatch (ADR 0015). One failing does not stop the
	// other: each is a pass over what the developer opted into. The dispatch pass unblocks before
	// it picks.
	ctx := context.Background()
	return errors.Join(mergePass(ctx, cfg, stdout, h), dispatchPass(ctx, cfg, stdout, h))
}

// mergePass runs the auto-merge pass for the projects whose config has a policy. With none, it
// looks up neither gh nor the worklog. A Linear workspace in cfg gives it Linear access, to read
// the issue of a Linear-dispatched PR.
func mergePass(ctx context.Context, cfg config.Config, stdout io.Writer, h host) error {
	if !slices.ContainsFunc(slices.Collect(maps.Values(cfg.Projects)), func(p config.Project) bool { return p.AutoMerge != nil }) {
		return nil
	}
	gh, err := h.lookPath("gh")
	if err != nil {
		return fmt.Errorf("auto-merge: %w", err)
	}
	wl, err := worklogClient(cfg, h)
	if err != nil {
		return fmt.Errorf("auto-merge: %w", err)
	}
	p := automerge.Pass{
		GitHub: automerge.NewGitHub(runner(gh, h.environ)),
		Notes:  wl,
		Out:    stdout,
	}
	if len(cfg.Linear) > 0 {
		p.Linear = tracker.NewLinear(&http.Client{Timeout: time.Minute}, h.linear, linearKeys(cfg, h))
	}
	return p.Run(ctx, cfg.Projects)
}

// worklogClient is the client of the worklog's CLI that cfg names: [worklog] command, an absolute
// path or a name looked up on PATH, and its --config.
func worklogClient(cfg config.Config, h host) (*worklog.Client, error) {
	name := cfg.Worklog.Command
	if name == "" {
		name = config.WorklogCommand
	}
	path := name
	if !filepath.IsAbs(path) {
		var err error
		if path, err = h.lookPath(name); err != nil {
			return nil, fmt.Errorf("worklog: %w", err)
		}
	}
	return worklog.New(runner(path, h.environ), cfg.Worklog.Config), nil
}

// dispatchPass runs the dispatch pass for the projects whose config has a dispatch table. With
// none, it looks up neither gh, the worklog nor Linear. A GitHub project's issues need gh on
// PATH; with it missing the pass reports each such project and still serves the Linear ones.
func dispatchPass(ctx context.Context, cfg config.Config, stdout io.Writer, h host) error {
	if !slices.ContainsFunc(slices.Collect(maps.Values(cfg.Projects)), func(p config.Project) bool { return p.Dispatch != nil }) {
		return nil
	}
	wl, err := worklogClient(cfg, h)
	if err != nil {
		return fmt.Errorf("dispatch: %w", err)
	}
	p := dispatch.Pass{Notes: wl, Out: stdout}
	if gh, err := h.lookPath("gh"); err == nil {
		p.GitHub = tracker.NewGitHub(runner(gh, h.environ))
		p.Reviews = automerge.NewGitHub(runner(gh, h.environ))
	}
	// Without rex the unblock step leaves a running worker to the worklog's own guard.
	if path, err := h.lookPath("rex"); err == nil {
		p.Agents = rexAgents{rex.New(path, h.environ)}
	}
	if len(cfg.Linear) > 0 {
		p.Linear = tracker.NewLinear(&http.Client{Timeout: time.Minute}, h.linear, linearKeys(cfg, h))
	}
	return p.Run(ctx, cfg)
}

// rexAgents reads the status of rex's agents, by pane.
type rexAgents struct{ c rex.Client }

func (r rexAgents) Statuses(ctx context.Context) (map[string]string, error) {
	as, err := r.c.AgentList(ctx)
	if err != nil {
		return nil, err
	}
	m := make(map[string]string, len(as))
	for _, a := range as {
		m[a.Pane] = a.Status
	}
	return m, nil
}

// linearKeys are the API keys of the Linear workspaces in cfg: each runs its workspace's
// api_key_command at most once, when a Linear call first needs the key, as the worklog's does.
// A failing command's error carries its standard error only, as its standard output may hold a
// key.
func linearKeys(cfg config.Config, h host) map[string]tracker.Key {
	keys := make(map[string]tracker.Key, len(cfg.Linear))
	for ws, l := range cfg.Linear {
		argv := l.APIKeyCommand
		keys[ws] = tracker.OnceKey(func(ctx context.Context) ([]byte, error) {
			path, err := h.lookPath(argv[0])
			if err != nil {
				return nil, fmt.Errorf("linear.%s.api_key_command: %w", ws, err)
			}
			out, err := command.Run(ctx, path, "", h.environ, argv[1:])
			if exit := (*command.ExitError)(nil); errors.As(err, &exit) {
				return nil, fmt.Errorf("linear.%s.api_key_command %s exited non-zero: %s", ws, argv[0],
					strings.TrimSpace(string(exit.Stderr)))
			}
			if err != nil {
				return nil, fmt.Errorf("linear.%s.api_key_command: %w", ws, err)
			}
			return out, nil
		})
	}
	return keys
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
