// Command worklog keeps the day's worklog note and dispatches its work (docs/spec.md). It is
// the first tool of the quartermaster suite (ADR 0009).
//
// main is the one place that reads the process's environment, home, cwd and clock, finds
// jj, git, gh and rex on PATH, and runs each Linear workspace's api_key_command; it passes
// what it found down to every package.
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
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/firefly-engineering/quartermaster/internal/command"
	"github.com/firefly-engineering/quartermaster/internal/private"
	"github.com/firefly-engineering/quartermaster/internal/tracker"
	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/engine"
	"github.com/firefly-engineering/quartermaster/worklog/internal/ritual"
	qmsend "github.com/firefly-engineering/quartermaster/worklog/internal/send"
	"github.com/firefly-engineering/quartermaster/worklog/internal/server"
	"github.com/firefly-engineering/quartermaster/worklog/internal/tools"
)

var version = "dev"

// host is what main reads from the process, gathered once so tests can stand in for it.
type host struct {
	getenv   func(string) string
	environ  []string // handed to jj, git, gh and rex
	home     string   // "" when unknown
	cwd      string   // relative --config and --vault resolve against it; "" when unknown
	lookPath func(string) (string, error)
	now      func() time.Time
}

func osHost() host {
	home, _ := os.UserHomeDir()
	cwd, _ := os.Getwd()
	return host{
		getenv: os.Getenv, environ: os.Environ(), home: home, cwd: cwd,
		lookPath: exec.LookPath, now: time.Now,
	}
}

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr, osHost()))
}

func usage(stderr io.Writer) int {
	verbs := strings.Join(tools.Verbs(tools.All(tools.Deps{})), "|")
	_, _ = fmt.Fprintln(stderr, "usage: worklog version\n"+
		"       worklog serve [--config <file>] [--vault <repo>]\n"+
		"       worklog note [--config <file>] [--vault <repo>] "+verbs+" [<json input>]\n"+
		"       worklog send <vault> <date> <item-id>\n"+
		"       worklog jump [--config <file>] [--vault <repo>] [--date <date>] <item-id | pane-id>\n"+
		"       worklog jump [--config <file>] [--vault <repo>] --back")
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
	case "serve":
		return serve(args[1:], stderr, h)
	case "note":
		return note(args[1:], stdout, stderr, h)
	case "jump":
		return jump(args[1:], stdout, stderr, h)
	case "send":
		if len(args) != 4 {
			return usage(stderr)
		}
		return send(args[1:], stdout, stderr, h)
	}
	return usage(stderr)
}

// send runs the ▶ button handler (spec §9.1) with the default configuration, and rex and jj
// found by h. A rex not found stays "", which Send reports only once the date and id are
// valid.
func send(args []string, stdout, stderr io.Writer, h host) int {
	cfg, err := config.Load(config.Options{Home: h.home, DefaultPath: defaultConfigPath(h.getenv, h.home)})
	if err == nil {
		err = verifyPrivate(context.Background(), &cfg, h, stderr)
	}
	if err == nil {
		d := deps(cfg, h)
		e := &engine.Engine{Repo: cfg.Vault.Repo, Dir: cfg.Vault.Dir, JJ: d.JJ, Env: d.Env}
		var sent qmsend.Sent
		sent, err = qmsend.Sender{Config: cfg, Engine: e, Rex: d.Rex, Env: d.Env}.
			Send(context.Background(), args[0], args[1], args[2])
		if err == nil {
			_, err = fmt.Fprintln(stdout, sent)
		}
	}
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "worklog send:", err)
		return 1
	}
	return 0
}

// defaultConfigPath is the user file's default path (spec §3): $XDG_CONFIG_HOME, else
// ~/.config, joined with quartermaster/worklog.toml. A relative XDG_CONFIG_HOME is ignored, as
// the XDG spec requires. It returns "" when neither base is known.
func defaultConfigPath(getenv func(string) string, home string) string {
	base := getenv("XDG_CONFIG_HOME")
	if !filepath.IsAbs(base) {
		if home == "" {
			return ""
		}
		base = filepath.Join(home, ".config")
	}
	return filepath.Join(base, "quartermaster", "worklog.toml")
}

// errUsage is a command line that does not parse.
var errUsage = errors.New("usage")

// configFlags parses the --config and --vault flags of a subcommand, then loads the
// configuration. It returns the arguments after the flags.
func configFlags(name string, args []string, stderr io.Writer, h host) (config.Config, []string, error) {
	return configFlagsWith(name, args, stderr, h, func(*flag.FlagSet) {})
}

// configFlagsWith is configFlags for a subcommand with flags of its own, which extra defines
// before the parse.
func configFlagsWith(name string, args []string, stderr io.Writer, h host, extra func(*flag.FlagSet)) (config.Config, []string, error) {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(stderr)
	extra(fs)
	cfgFile := fs.String("config", "", "the config file, instead of the default one")
	vault := fs.String("vault", "", "the repo holding the vault, overriding vault.repo")
	if err := fs.Parse(args); err != nil {
		return config.Config{}, nil, errUsage // the flag package has said why
	}
	cfg, err := config.Load(config.Options{
		Home:        h.home,
		DefaultPath: defaultConfigPath(h.getenv, h.home),
		Config:      absolute(*cfgFile, h.cwd),
		Vault:       absolute(*vault, h.cwd),
	})
	if err == nil {
		err = verifyPrivate(context.Background(), &cfg, h, stderr)
	}
	return cfg, fs.Args(), err
}

// verifyPrivate refuses a project whose private remote has origin's URL (ADR 0017). Load checks
// the remote's name and reads no repo, so the URLs, which `git remote get-url` reads in the
// project's checkout, are compared here, once per process and only for projects that have a
// private tracker. A remote that is not one of the checkout's is no failure: the project's
// private config is dropped from cfg before any tracker is built, so its tasks are neither read
// nor written, and the finding goes to stderr and to refresh's warnings (Projects.PrivateOff).
func verifyPrivate(ctx context.Context, cfg *config.Config, h host, stderr io.Writer) error {
	var errs []error
	var git private.Git // looked up at the first private project: a config with none needs no git
	for _, repo := range slices.Sorted(maps.Keys(cfg.Projects.Repos)) {
		p := cfg.Projects.Repos[repo].Private
		if p == nil {
			continue
		}
		if git == nil {
			git = private.GitRunner(h.path("git"), h.environ)
		}
		dir := cfg.Projects.Project(repo).Path
		if dir == "" {
			errs = append(errs, fmt.Errorf("projects.%q.private: no checkout path: set projects.root or its path", repo))
			continue
		}
		err := private.Verify(ctx, git, dir, p.Remote)
		if private.Off(err) {
			pr := cfg.Projects.Repos[repo]
			pr.Private = nil
			cfg.Projects.Repos[repo] = pr
			if cfg.Projects.PrivateOff == nil {
				cfg.Projects.PrivateOff = map[string]string{}
			}
			cfg.Projects.PrivateOff[repo] = err.Error()
			_, _ = fmt.Fprintf(stderr, "worklog: %s: %v\n", repo, err)
		} else if err != nil {
			errs = append(errs, fmt.Errorf("projects.%q.private: %w", repo, err))
		}
	}
	return errors.Join(errs...)
}

// path is the executable name found on PATH, "" when it is not.
func (h host) path(name string) string {
	p, _ := h.lookPath(name)
	return p
}

// beadwork is the private trackers of the projects of cfg that have one, each synced around its
// reads and writes (ADR 0017); nil when none has. bw runs in the project's main checkout, the
// path the worklog knows it by, and is looked up only when a call needs it.
func beadwork(cfg config.Config, h host) *tracker.SyncedBeadwork {
	dirs := map[string]string{}
	for repo, pr := range cfg.Projects.Repos {
		if pr.Private != nil {
			dirs[repo] = cfg.Projects.Project(repo).Path
		}
	}
	if len(dirs) == 0 {
		return nil
	}
	return tracker.NewSyncedBeadwork(tracker.NewBeadwork(private.BeadworkRunner(h.path("bw"), h.environ), private.Checkouts(dirs)))
}

// absolute resolves a relative flag path against cwd, which config.Load never does. A path
// starting with `~` is left for Load to expand.
func absolute(p, cwd string) string {
	if p == "" || filepath.IsAbs(p) || p == "~" || strings.HasPrefix(p, "~/") || cwd == "" {
		return p
	}
	return filepath.Join(cwd, p)
}

// deps are the tools' dependencies, from the configuration and the host.
func deps(cfg config.Config, h host) tools.Deps {
	// Each "" is fine until a tool needs it: jj for a jj vault or project, git for a git
	// project, gh for refresh (which reports it missing, per item), rex to refresh, send or
	// dispatch.
	jj, _ := h.lookPath("jj")
	git, _ := h.lookPath("git")
	gh, _ := h.lookPath("gh")
	rex, _ := h.lookPath("rex")
	return tools.Deps{Config: cfg, Now: h.now, JJ: jj, Git: git, GH: gh, Rex: rex, Env: h.environ,
		Ritual:   ritualRunner(h),
		Linear:   tracker.NewLinear(&http.Client{Timeout: time.Minute}, tracker.LinearEndpoint, linearKeys(cfg, h)),
		Beadwork: beadwork(cfg, h)}
}

// ritualRunner runs a ritual's check (ADR 0019): argv[0] looked up on PATH, the rest its
// arguments, in this process's environment. The standard output is dropped by the caller's
// contract: ritual reads an ExitError's standard error only, as a check may print a token.
func ritualRunner(h host) ritual.Runner {
	return func(ctx context.Context, argv []string) error {
		path, err := h.lookPath(argv[0])
		if err != nil {
			return err
		}
		_, err = command.Run(ctx, path, "", h.environ, argv[1:])
		return err
	}
}

// linearKeys are the API keys of the Linear workspaces in cfg: each runs its workspace's
// api_key_command at most once, when a Linear call first needs it. A failing command's error
// carries its standard error only, as its standard output may hold a key.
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

// jump focuses a pane in rex (ADR 0014): the one an item's marker records, or one named by id,
// or, with --back, where focus was before. It is a CLI verb only, for the user's own terminal.
func jump(args []string, stdout, stderr io.Writer, h host) int {
	var date string
	var back bool
	cfg, rest, err := configFlagsWith("jump", args, stderr, h, func(fs *flag.FlagSet) {
		fs.StringVar(&date, "date", "", "the date of the note holding the item, YYYY-MM-DD; today when absent")
		fs.BoolVar(&back, "back", false, "return to where focus was before its last change")
	})
	if errors.Is(err, errUsage) || err == nil && (back && len(rest) != 0 || !back && len(rest) != 1) {
		return usage(stderr)
	}
	var out tools.JumpOutput
	if err == nil {
		var target string
		if !back {
			target = rest[0]
		}
		out, err = deps(cfg, h).Jump(context.Background(), date, target, back)
	}
	if err == nil {
		_, err = fmt.Fprintln(stdout, "focused", out.Pane)
	}
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "worklog jump:", err)
		return 1
	}
	return 0
}

// serve runs the MCP server on stdin and stdout until the client disconnects.
func serve(args []string, stderr io.Writer, h host) int {
	cfg, rest, err := configFlags("serve", args, stderr, h)
	if errors.Is(err, errUsage) || err == nil && len(rest) > 0 {
		return usage(stderr)
	}
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "worklog serve:", err)
		return 1
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	s, err := server.New(version, tools.All(deps(cfg, h))...)
	if err == nil {
		err = s.Run(ctx, &mcp.StdioTransport{})
	}
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "worklog serve:", err)
		return 1
	}
	return 0
}

// note runs one tool as a verb: its input is one JSON object argument, `{}` when absent, and
// its output JSON is printed.
func note(args []string, stdout, stderr io.Writer, h host) int {
	cfg, rest, err := configFlags("note", args, stderr, h)
	if errors.Is(err, errUsage) || err == nil && (len(rest) == 0 || len(rest) > 2) {
		return usage(stderr)
	}
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "worklog note:", err)
		return 1
	}
	var input []byte
	if len(rest) == 2 {
		input = []byte(rest[1])
	}
	err = tools.RunVerb(context.Background(), tools.All(deps(cfg, h)), rest[0], input, stdout)
	if errors.Is(err, tools.ErrUnknownVerb) {
		return usage(stderr)
	}
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "worklog note %s: %v\n", rest[0], err)
		return 1
	}
	return 0
}
