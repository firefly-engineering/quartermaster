// Command worklog keeps the day's worklog note and dispatches its work (docs/spec.md). It is
// the first tool of the quartermaster suite (ADR 0009).
//
// main is the one place that reads the process's environment, home, cwd and clock, finds
// jj, git, gh and rex on PATH, and runs each Linear workspace's api_key_command and each Jira site's api_token_command; it passes
// what it found down to every package.
package main

import (
	"bufio"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/firefly-engineering/quartermaster/internal/command"
	"github.com/firefly-engineering/quartermaster/internal/decision"
	"github.com/firefly-engineering/quartermaster/internal/ghcache"
	"github.com/firefly-engineering/quartermaster/internal/identity"
	"github.com/firefly-engineering/quartermaster/internal/private"
	"github.com/firefly-engineering/quartermaster/internal/quota"
	"github.com/firefly-engineering/quartermaster/internal/rex"
	"github.com/firefly-engineering/quartermaster/internal/tracker"
	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/dash"
	"github.com/firefly-engineering/quartermaster/worklog/internal/dashboard"
	"github.com/firefly-engineering/quartermaster/worklog/internal/environment"
	"github.com/firefly-engineering/quartermaster/worklog/internal/hosttools"
	"github.com/firefly-engineering/quartermaster/worklog/internal/machine"
	qmnote "github.com/firefly-engineering/quartermaster/worklog/internal/note"
	"github.com/firefly-engineering/quartermaster/worklog/internal/publish"
	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
	"github.com/firefly-engineering/quartermaster/worklog/internal/review"
	"github.com/firefly-engineering/quartermaster/worklog/internal/ritual"
	qmrun "github.com/firefly-engineering/quartermaster/worklog/internal/run"
	"github.com/firefly-engineering/quartermaster/worklog/internal/sandbox"
	qmsend "github.com/firefly-engineering/quartermaster/worklog/internal/send"
	"github.com/firefly-engineering/quartermaster/worklog/internal/tools"
	"github.com/firefly-engineering/quartermaster/worklog/internal/vm"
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
	arg0     string    // os.Args[0], the name or path this process was invoked with; "" when unknown
	exe      string    // this executable's path, which a ritual's tab runs; "" when unknown
	stdin    io.Reader // what `quota record` reads, and `dash` its keys from; nil reads nothing
	wake     *waker    // run sets it: what a verb run by hand does to wake bosun
	usage    string    // Claude's usage endpoint
	tmp      string    // the directory for temporary files
	// terminal is the size of the terminal this process reads from and writes to, ok false when it
	// has none; nil is none.
	terminal func() (width, height int, ok bool)
	// decisionsURL is the Gemini Decisions endpoint.
	decisionsURL string
}

// waker writes bosun's wake file once a verb run by hand has changed a record or published
// (docs/bosun.md, "Pace"). The file is written when the verb is done, so bosun reads what it
// left. A nil *waker, or one with no path, wakes none.
type waker struct {
	path  string // [bosun] wake; "" for no bosun
	off   bool   // --no-wake: bosun is the caller
	dirty bool
}

// mark records that there is something to wake bosun for.
func (w *waker) mark() {
	if w != nil {
		w.dirty = true
	}
}

// wrote marks a change to a record, or to what bosun works on.
func (w *waker) wrote(rel string) {
	if strings.HasPrefix(rel, record.Dir+"/") || rel == dashboard.ProjectsFile {
		w.mark()
	}
}

// flush writes the wake file when marked; a failure is said on stderr and fails nothing, as
// bosun's own pace serves the change later.
func (w *waker) flush(stderr io.Writer, now func() time.Time) {
	if w == nil || !w.dirty || w.off || w.path == "" {
		return
	}
	if now == nil {
		now = time.Now
	}
	err := os.MkdirAll(filepath.Dir(w.path), 0o755)
	if err == nil {
		// New content, not only a new time: launchd watches the file.
		err = os.WriteFile(w.path, []byte(now().UTC().Format(time.RFC3339Nano)+"\n"), 0o644)
	}
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "worklog: waking bosun:", err)
	}
}

func osHost() host {
	home, _ := os.UserHomeDir()
	cwd, _ := os.Getwd()
	exe, _ := os.Executable()
	var arg0 string
	if len(os.Args) > 0 {
		arg0 = os.Args[0]
	}
	return host{arg0: arg0, exe: exe, stdin: os.Stdin, usage: quota.UsageEndpoint,
		decisionsURL: decision.GeminiEndpoint, tmp: os.TempDir(),
		getenv: os.Getenv, environ: os.Environ(), home: home, cwd: cwd,
		lookPath: exec.LookPath, now: time.Now,
		terminal: func() (int, int, bool) { return dash.Terminal(os.Stdin, os.Stdout) },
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
		"       worklog send [--config <file>] [--vault <repo>] <vault> <date> <record-id>\n"+
		"       worklog jump [--config <file>] [--vault <repo>] [--date <date>] [--machine <name>] <record-id | pane-id>\n"+
		"       worklog jump [--config <file>] [--vault <repo>] --back\n"+
		"       worklog ritual [--config <file>] [--vault <repo>] [--date <date>] [--run] <name>\n"+
		"       worklog review [--config <file>] [--vault <repo>] [--date <date>] [--hold] <record-id>\n"+
		"       worklog publish [--config <file>] [--vault <repo>] [--date <date>] [--force] <record-id>\n"+
		"       worklog dashboard [--config <file>] [--vault <repo>] [--force]\n"+
		"       worklog dash [--config <file>] [--vault <repo>]\n"+
		"       worklog migrate [--config <file>] [--vault <repo>] [--date <date>]\n"+
		"       worklog config check [--config <file>] [--file-only]\n"+
		"       worklog preflight [--config <file>]\n"+
		"       worklog environment prepare [--config <file>] [--from-scratch] <name> [<owner/repo>]\n"+
		"       worklog environment prepare [--config <file>] --machine <machine> <owner/repo>\n"+
		"       worklog environment tend [--config <file>] [--vault <repo>] [<json input>]\n"+
		"       worklog reports [--config <file>] [--vault <repo>]\n"+
		"       worklog renew [--config <file>] [--vault <repo>]\n"+
		"       worklog decisions [--config <file>]\n"+
		"       worklog quota record --account <name>   (Claude Code's status line JSON on stdin)")
	return 2
}

func run(args []string, stdout, stderr io.Writer, h host) int {
	h.wake = &waker{}
	defer h.wake.flush(stderr, h.now)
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
	case "dashboard":
		return dashboardVerb(args[1:], stdout, stderr, h)
	case "dash":
		return dashVerb(args[1:], stdout, stderr, h)
	case "migrate":
		return migrateVerb(args[1:], stdout, stderr, h)
	case "ritual":
		return ritualVerb(args[1:], stdout, stderr, h)
	case "review":
		return reviewVerb(args[1:], stdout, stderr, h)
	case "publish":
		return publishVerb(args[1:], stdout, stderr, h)
	case "config":
		return configVerb(args[1:], stderr, h)
	case "reports":
		return reportsVerb(args[1:], stdout, stderr, h)
	case "renew":
		return renewVerb(args[1:], stdout, stderr, h)
	case "preflight":
		return preflightVerb(args[1:], stdout, stderr, h)
	case "environment":
		return environmentVerb(args[1:], stdout, stderr, h)
	case "decisions":
		return decisionsVerb(args[1:], stdout, stderr, h)
	case "quota":
		return quotaVerb(args[1:], stderr, h)
	case "send":
		return send(args[1:], stdout, stderr, h)
	}
	return usage(stderr)
}

// dashboardVerb writes the vault's Work items.base and Dashboard.md (ADR 0021); a file the
// developer edited is kept unless --force. It is refused when the config turns Obsidian's surface off.
func dashboardVerb(args []string, stdout, stderr io.Writer, h host) int {
	var force bool
	cfg, rest, err := configFlagsWith("dashboard", args, stderr, h, func(fs *flag.FlagSet) {
		fs.BoolVar(&force, "force", false, "overwrite a file you edited with the generated one")
	})
	if errors.Is(err, errUsage) || err == nil && len(rest) != 0 {
		return usage(stderr)
	}
	if err == nil {
		var in []byte
		if in, err = json.Marshal(tools.DashboardInput{Force: force}); err == nil {
			err = tools.RunVerb(context.Background(), tools.All(deps(cfg, h)), "dashboard", in, stdout)
		}
	}
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "worklog dashboard:", err)
		return 1
	}
	return 0
}

// dashVerb is `worklog dash`: the dashboard in this terminal, live, until the developer quits it
// (ADR 0031). With no terminal, or a dumb one, it prints the view once. It writes nothing itself:
// an action the developer invokes is a `worklog` of its own. Either form is refused when the config
// turns the terminal's surface off.
func dashVerb(args []string, stdout, stderr io.Writer, h host) int {
	cfg, rest, err := configFlags("dash", args, stderr, h)
	if errors.Is(err, errUsage) || err == nil && len(rest) != 0 {
		return usage(stderr)
	}
	if err == nil {
		err = cfg.CheckSurface(config.Terminal)
	}
	if err == nil {
		o := dashOptions(cfg, h)
		live := false
		if h.terminal != nil && h.getenv("TERM") != "dumb" {
			o.Width, o.Height, live = h.terminal()
		}
		if live {
			o.In, o.Out, o.Env, o.Color = h.stdin, stdout, h.environ, h.getenv("NO_COLOR") == ""
			err = dash.Run(o)
		} else {
			err = dash.Print(stdout, o)
		}
	}
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "worklog dash:", err)
		return 1
	}
	return 0
}

// dashOptions are the dashboard's, but for its terminal.
func dashOptions(cfg config.Config, h host) dash.Options {
	init := dashSnapshot(cfg, h)
	prog := config.NewProgramWatch(invokedPath(h))
	return dash.Options{
		Read: init.Read, Sources: init.Sources, Diff: init.Diff, Now: h.now,
		Reload: dashReloader(cfg, h, init), StaleProgram: prog.Changed,
		ConfigWarnings: init.Warnings,
		Vault:          init.Vault, Flags: init.Flags,
		Command: func(args []string) (string, error) {
			if h.exe == "" {
				return "", errors.New("cannot find this worklog executable to run")
			}
			out, err := command.Call{Path: h.exe, Env: h.environ, Args: args, Detached: true}.Run(context.Background())
			if exit := (*command.ExitError)(nil); errors.As(err, &exit) {
				err = errors.New(cmp.Or(exit.Message(), "it exited non-zero and said nothing"))
			}
			return string(out), err
		},
		Editor: editor(h), TempDir: h.tmp,
	}
}

// editor runs the developer's editor on a file: $VISUAL, else $EDITOR, nil when neither is set. It
// is a shell command, with arguments and quotes of its own, so a shell reads it, as git has it.
func editor(h host) func(path string) *exec.Cmd {
	editor := cmp.Or(strings.TrimSpace(h.getenv("VISUAL")), strings.TrimSpace(h.getenv("EDITOR")))
	if editor == "" {
		return nil
	}
	return func(path string) *exec.Cmd {
		cmd := exec.Command("/bin/sh", "-c", editor+` "$@"`, "sh", path)
		cmd.Env = h.environ
		return cmd
	}
}

// migrateVerb turns the open items of the latest note of the old layout into records (ADR 0021),
// once; the note of --date instead when given. Running it again changes nothing.
func migrateVerb(args []string, stdout, stderr io.Writer, h host) int {
	var date string
	cfg, rest, err := configFlagsWith("migrate", args, stderr, h, func(fs *flag.FlagSet) {
		fs.StringVar(&date, "date", "", "migrate the note of this date, YYYY-MM-DD, not the latest of the old layout")
	})
	if errors.Is(err, errUsage) || err == nil && len(rest) != 0 {
		return usage(stderr)
	}
	if err == nil {
		var in []byte
		if in, err = json.Marshal(tools.MigrateInput{Date: date}); err == nil {
			err = tools.RunVerb(context.Background(), tools.All(deps(cfg, h)), "migrate", in, stdout)
		}
	}
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "worklog migrate:", err)
		return 1
	}
	return 0
}

// send runs the ▶ button handler (spec §9.1): --config and --vault before the first positional
// argument load the configuration as other subcommands do, and rex and jj are found by h. A rex
// not found stays "", which Send reports only once the date and id are valid.
func send(args []string, stdout, stderr io.Writer, h host) int {
	cfg, rest, err := configFlags("send", args, stderr, h)
	if errors.Is(err, errUsage) || err == nil && len(rest) != 3 {
		return usage(stderr)
	}
	if err == nil {
		var out string
		if out, err = deps(cfg, h).Click(context.Background(), rest[0], rest[1], rest[2]); err == nil {
			_, err = fmt.Fprintln(stdout, out)
		}
	}
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "worklog send:", err)
		return 1
	}
	return 0
}

// ritualVerb is `worklog ritual <name>`: it opens a rex tab, in the developer's current session,
// that runs `worklog ritual --run <name>`. With --run it is that tab's program: it runs the
// ritual's action here, in this terminal, and then its check, which closes the item when it
// passes (ADR 0019). Neither form is a tool: an agent never runs an action.
func ritualVerb(args []string, stdout, stderr io.Writer, h host) int {
	var date string
	var runHere bool
	cfg, rest, err := configFlagsWith("ritual", args, stderr, h, func(fs *flag.FlagSet) {
		fs.StringVar(&date, "date", "", "the date of the note holding the ritual's item, YYYY-MM-DD; today when absent")
		fs.BoolVar(&runHere, "run", false, "run the action here, then the check, instead of opening a tab for it")
	})
	if errors.Is(err, errUsage) || err == nil && len(rest) != 1 {
		return usage(stderr)
	}
	if err == nil && date != "" && !qmnote.IsDate(date) {
		err = fmt.Errorf("not a date: %q", date)
	}
	if err == nil {
		d := deps(cfg, h)
		if runHere {
			var ran tools.RitualRan
			if ran, err = d.RitualExec(context.Background(), date, rest[0]); err == nil {
				if ran.ActionErr != nil {
					_, _ = fmt.Fprintf(stdout, "the action ended with: %v\n", ran.ActionErr)
				}
				if ran.State.Due {
					_, err = fmt.Fprintf(stdout, "ritual %s is still due: %s\n", rest[0], ran.State.Why)
				} else {
					_, err = fmt.Fprintf(stdout, "ritual %s: check passed\n", rest[0])
				}
			}
		} else {
			var opened tools.RitualOpened
			if opened, err = d.RitualOpen(context.Background(), date, rest[0]); err == nil {
				_, err = fmt.Fprintln(stdout, opened)
			}
		}
	}
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "worklog ritual:", err)
		return 1
	}
	return 0
}

// reviewVerb is `worklog review <id>`, the program of the tab a send on an IN_REVIEW record
// opens (spec §9.1), or one whose run is to be reviewed before it is published: tuicr on the record's
// PR, or its run's change, in this terminal, then the comments sent to the worker, or a merge or the
// publish asked for on the terminal. --hold is for a tab that closes with it: a failure or a warning
// then stays until enter. Not a tool: it waits on the developer.
func reviewVerb(args []string, stdout, stderr io.Writer, h host) int {
	var date string
	var hold bool
	cfg, rest, err := configFlagsWith("review", args, stderr, h, func(fs *flag.FlagSet) {
		fs.BoolVar(&hold, "hold", false, "after a failure or a warning, wait for enter before ending")
		fs.StringVar(&date, "date", "", "the date naming the commit of the record's update, YYYY-MM-DD; today when absent")
	})
	if errors.Is(err, errUsage) || err == nil && len(rest) != 1 {
		return usage(stderr)
	}
	if err == nil {
		var res review.Result
		if res, err = deps(cfg, h).Review(context.Background(), date, rest[0], h.stdin, stdout); err == nil {
			h.wake.mark()
			_, err = fmt.Fprintln(stdout, res)
		}
		for _, w := range res.Warnings {
			_, _ = fmt.Fprintln(stderr, "worklog review: warning:", publish.Printable(w))
		}
		hold = hold && (err != nil || len(res.Warnings) > 0)
	}
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "worklog review:", err)
	}
	if hold && h.stdin != nil {
		_, _ = fmt.Fprint(stderr, "press enter to close ")
		_, _ = bufio.NewReader(h.stdin).ReadString('\n')
	}
	if err != nil {
		return 1
	}
	return 0
}

// publishVerb is `worklog publish [--force] <id>` (spec §9.2): the publisher on one sandboxed
// run awaiting publication, a review or refused; --force passes the deny, size and review
// gates with no question, for scripts: `worklog review` is how a developer passes them. Not a tool:
// forcing is the developer's call.
func publishVerb(args []string, stdout, stderr io.Writer, h host) int {
	var date string
	var force bool
	cfg, rest, err := configFlagsWith("publish", args, stderr, h, func(fs *flag.FlagSet) {
		fs.StringVar(&date, "date", "", "the date naming the commit of the record's update, YYYY-MM-DD; today when absent")
		fs.BoolVar(&force, "force", false, "publish past the deny, size and review gates")
	})
	if errors.Is(err, errUsage) || err == nil && len(rest) != 1 {
		return usage(stderr)
	}
	if err == nil {
		var a qmrun.Applied
		var warnings []string
		a, warnings, err = deps(cfg, h).Publish(context.Background(), date, rest[0], force)
		for _, w := range warnings {
			_, _ = fmt.Fprintln(stderr, "worklog publish: warning:", w)
		}
		if err == nil {
			h.wake.mark()
			_, err = fmt.Fprintln(stdout, a.Item, a.To, publish.Printable(a.Summary))
		}
	}
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "worklog publish:", err)
		return 1
	}
	return 0
}

// preflightVerb is `worklog preflight [--config <file>]`: it checks, on this process's PATH,
// that each sandboxed harness can be launched (environment.Environment.Preflight), and that each configured
// machine answers and has what it declares, and that the github_minter of each identity in use is there, prints one line per thing
// missing and one per warning, and exits 1 when something is missing, else 0. Like `config check` it touches no vault
// or checkout; of the state directory, only what a nix store said a program needs is read and kept.
func preflightVerb(args []string, stdout, stderr io.Writer, h host) int {
	fs := flag.NewFlagSet("preflight", flag.ContinueOnError)
	fs.SetOutput(stderr)
	cfgFile := fs.String("config", "", "the config file, instead of the default one")
	if err := fs.Parse(args); err != nil || fs.NArg() != 0 {
		return usage(stderr)
	}
	cfg, err := config.Load(config.Options{
		Home:        h.home,
		DefaultPath: defaultConfigPath(h.getenv, h.home),
		Config:      absolute(*cfgFile, h.cwd),
		NoCheckouts: true,
	})
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "worklog preflight:", err)
		return 1
	}
	ht := hosttools.Tools{Rex: rex.New(h.path("rex"), h.environ), Env: h.environ}
	vms := vmPaths(h, ht)
	vms.AskBuilder = true // the developer asks, and can wait
	code := 0
	away := machines(cfg, h, ht)
	envs := runEnvironment(cfg, h, ht, vms, away)
	for _, p := range tools.PreflightMachines(context.Background(), cfg, envs, ht, away) {
		for _, line := range p.Failures {
			_, _ = fmt.Fprintf(stdout, "machine %s: %s\n", p.Machine, line)
			code = 1
		}
		for _, line := range p.Warnings {
			_, _ = fmt.Fprintf(stdout, "warning: machine %s: %s\n", p.Machine, line)
		}
	}
	for _, p := range tools.PreflightIdentities(cfg, ht.Env) {
		for _, line := range p.Failures {
			_, _ = fmt.Fprintln(stdout, line)
			code = 1
		}
	}
	for _, p := range tools.Preflights(context.Background(), cfg, envs) {
		in := ""
		switch {
		case p.ReviewOnly:
			in = "a review in the default playpen: "
		case p.Environment != "":
			in = "environment " + p.Environment + ": "
		}
		for _, line := range p.Failures {
			_, _ = fmt.Fprintln(stdout, in+line)
			code = 1
		}
		for _, line := range p.Warnings {
			_, _ = fmt.Fprintln(stdout, "warning:", in+line)
		}
	}
	return code
}

// decisionsVerb is `worklog decisions [--config <file>]` (spec §9.4): the backend decisions are put
// to, this month's spend and today's calls, each with its cap, whether or not one is configured.
// It asks nothing and writes nothing.
func decisionsVerb(args []string, stdout, stderr io.Writer, h host) int {
	fs := flag.NewFlagSet("decisions", flag.ContinueOnError)
	fs.SetOutput(stderr)
	cfgFile := fs.String("config", "", "the config file, instead of the default one")
	if err := fs.Parse(args); err != nil || fs.NArg() != 0 {
		return usage(stderr)
	}
	cfg, err := config.Load(config.Options{
		Home:        h.home,
		DefaultPath: defaultConfigPath(h.getenv, h.home),
		Config:      absolute(*cfgFile, h.cwd),
		NoCheckouts: true,
	})
	var u decision.Usage
	if err == nil {
		u, err = decisionModule(cfg, h).Usage()
	}
	if err == nil {
		d := cfg.Decisions
		backend := cmp.Or(d.Backend, "none, every decision takes the code's default")
		spent := fmt.Sprintf("%s spent in %s, no cap configured", decision.Dollars(u.SpentUSD), u.Month)
		if d.Gemini != nil {
			spent = fmt.Sprintf("%s of %s spent in %s", decision.Dollars(u.SpentUSD), decision.Dollars(d.Gemini.MaxUSDPerMonth), u.Month)
		}
		calls := fmt.Sprintf("%d calls on %s, no cap configured", u.Calls, u.Day)
		if d.Claude != nil {
			calls = fmt.Sprintf("%d of %d calls on %s", u.Calls, d.Claude.MaxCallsPerDay, u.Day)
		}
		_, err = fmt.Fprintf(stdout, "backend: %s\n%s: %s\n%s: %s\n", backend, decision.GeminiName, spent, decision.ClaudeName, calls)
	}
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "worklog decisions:", err)
		return 1
	}
	return 0
}

// decisionModule puts decisions to the backend cfg names, none by default (spec §9.4), counting in
// decisions.json of the worklog's state directory. Its commands are looked up on PATH and run in
// this process's environment.
func decisionModule(cfg config.Config, h host) decision.Module {
	d := cfg.Decisions
	m := decision.Module{StateFile: stateDir(h, "quartermaster", "worklog", "decisions.json"),
		Timeout: time.Duration(d.Timeout), Now: h.now}
	program := func(argv []string) decision.Program {
		return decision.Program{Argv: argv, LookPath: h.lookPath, Env: h.environ}
	}
	switch d.Backend {
	case decision.GeminiName:
		m.Backend = &decision.Gemini{Client: &http.Client{}, Endpoint: h.decisionsURL, Model: d.Gemini.Model,
			Key: program(d.Gemini.APIKeyCommand), USDPerMillionTokens: d.Gemini.USDPerMillionTokens,
			MaxUSDPerMonth: d.Gemini.MaxUSDPerMonth}
	case decision.ClaudeName:
		m.Backend = &decision.Claude{Command: program(d.Claude.Command), Model: d.Claude.Model,
			MaxCallsPerDay: d.Claude.MaxCallsPerDay, TempDir: h.tmp}
	}
	return m
}

// reportsVerb is `worklog reports`: the sandboxed runs' report files no record has applied, as
// JSON, `{"reports": {<record id>: <hash>}}`, for bosun's probe. It reads local state only.
func reportsVerb(args []string, stdout, stderr io.Writer, h host) int {
	cfg, rest, err := configFlags("reports", args, stderr, h)
	if errors.Is(err, errUsage) || err == nil && len(rest) != 0 {
		return usage(stderr)
	}
	if err == nil {
		var out struct {
			Reports map[string]string `json:"reports"`
		}
		if out.Reports, err = deps(cfg, h).Reports(context.Background()); err == nil {
			err = json.NewEncoder(stdout).Encode(out)
		}
	}
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "worklog reports:", err)
		return 1
	}
	return 0
}

// renewVerb is `worklog renew`: it renews the tokens of the live runs on other machines that are past half
// their life, for bosun's tick, and prints `{"renewed": [<record id>], "failed": [{"item", "machine",
// "reason"}]}`. A run that could not be served is in failed, and fails no command.
func renewVerb(args []string, stdout, stderr io.Writer, h host) int {
	cfg, rest, err := configFlags("renew", args, stderr, h)
	if errors.Is(err, errUsage) || err == nil && len(rest) != 0 {
		return usage(stderr)
	}
	if err == nil {
		var out tools.Renewal
		if out, err = deps(cfg, h).Renew(context.Background()); err == nil {
			err = json.NewEncoder(stdout).Encode(out)
		}
	}
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "worklog renew:", err)
		return 1
	}
	return 0
}

// quotaVerb is `worklog quota record --account <name>` (ADR 0020): it keeps the status line JSON
// on stdin as the account's latest usage reading, in the cache directory. A status line pipes
// into it unconditionally, so it prints nothing and exits 0 on any input, whatever it cannot
// keep; only a command line that is no `record --account <name>` is a usage error.
func quotaVerb(args []string, stderr io.Writer, h host) int {
	if len(args) == 0 || args[0] != "record" {
		return usage(stderr)
	}
	fs := flag.NewFlagSet("quota record", flag.ContinueOnError)
	fs.SetOutput(stderr)
	account := fs.String("account", "", "the account the reading is of: a harness's account, its kind by default")
	if err := fs.Parse(args[1:]); err != nil || *account == "" || fs.NArg() != 0 {
		return usage(stderr)
	}
	var in []byte
	if h.stdin != nil {
		in, _ = io.ReadAll(io.LimitReader(h.stdin, 1<<20))
	}
	now := time.Now
	if h.now != nil {
		now = h.now
	}
	_ = quota.Record(quota.CacheDir(h.getenv("XDG_CACHE_HOME"), h.home), *account, in, now())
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
// configuration. It returns the configuration (with its Flags set) and the arguments after the
// flags.
func configFlags(name string, args []string, stderr io.Writer, h host) (config.Config, []string, error) {
	return configFlagsWith(name, args, stderr, h, func(*flag.FlagSet) {})
}

// noteHelp answers `note --help` and `note <verb> --help`, reading no config and no vault; ok is
// false when args ask for neither.
func noteHelp(args []string, stdout, stderr io.Writer) (code int, ok bool) {
	fs, _, _ := newConfigFlags("note", io.Discard)
	err := fs.Parse(args)
	list := errors.Is(err, flag.ErrHelp)
	rest := fs.Args()
	if !list && (err != nil || len(rest) != 2 || rest[1] != "--help" && rest[1] != "-h") {
		return 0, false
	}
	all := tools.All(tools.Deps{})
	var text string
	if list {
		text, err = tools.HelpList(all), nil
	} else {
		text, err = tools.HelpVerb(all, rest[0])
	}
	if errors.Is(err, tools.ErrUnknownVerb) {
		return usage(stderr), true
	}
	if err == nil {
		_, err = io.WriteString(stdout, text)
	}
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "worklog note:", err)
		return 1, true
	}
	return 0, true
}

// newConfigFlags is the flag set of a subcommand that reads the configuration.
func newConfigFlags(name string, stderr io.Writer) (fs *flag.FlagSet, cfgFile, vault *string) {
	fs = flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(stderr)
	cfgFile = fs.String("config", "", "the config file, instead of the default one")
	vault = fs.String("vault", "", "the repo holding the vault, overriding vault.repo")
	fs.Bool("no-wake", false, "wake no bosun: the caller is bosun itself")
	return fs, cfgFile, vault
}

// configFlagsWith is configFlags for a subcommand with flags of its own, which extra defines
// before the parse.
func configFlagsWith(name string, args []string, stderr io.Writer, h host, extra func(*flag.FlagSet)) (config.Config, []string, error) {
	fs, cfgFile, vault := newConfigFlags(name, stderr)
	extra(fs)
	if err := fs.Parse(args); err != nil {
		return config.Config{}, nil, errUsage // the flag package has said why
	}
	cfg, err := loadConfig(config.Options{
		Home:        h.home,
		DefaultPath: defaultConfigPath(h.getenv, h.home),
		Config:      absolute(*cfgFile, h.cwd),
		Vault:       absolute(*vault, h.cwd),
	}, h, stderr)
	if err == nil && h.wake != nil {
		h.wake.path, h.wake.off = cfg.Bosun.Wake, fs.Lookup("no-wake").Value.String() == "true"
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
		pr := cfg.Projects.Project(repo)
		p := pr.Private
		if p == nil {
			continue
		}
		if git == nil {
			git = private.GitRunner(h.path("git"), h.environ)
		}
		dir := pr.Path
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
	for repo := range cfg.Projects.Repos {
		if pr := cfg.Projects.Project(repo); pr.Private != nil {
			dirs[repo] = pr.Path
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

// cacheDir is the worklog's cache directory: $XDG_CACHE_HOME, else ~/.cache, joined with
// quartermaster/worklog. A relative XDG_CACHE_HOME is ignored, as the XDG spec requires. It
// returns "" when neither base is known, which keeps the cache in memory only.
func cacheDir(getenv func(string) string, home string) string {
	return quota.CacheDir(getenv("XDG_CACHE_HOME"), home)
}

// agyTimeout bounds `agy usage --json`, which makes no model call.
const agyTimeout = 30 * time.Second

// quotaMeter reads the quotas a send resolves a tier's channel by (ADR 0024): claude's from the
// worklog's cache directory, where `worklog quota record` keeps it (refreshed by an account's
// usage_command or token_command when configured), antigravity's from `agy usage --json` when agy is on PATH.
// [quota] pace_margin is the margin, and grace the floor, as bosun's.
func quotaMeter(cfg config.Config, h host) quota.Meter {
	m := quota.Meter{Dir: cacheDir(h.getenv, h.home), Margin: cfg.Quota.PaceMargin, Grace: cfg.Quota.Grace, Now: h.now}
	if agy := h.path("agy"); agy != "" {
		m.Agy = func(ctx context.Context) ([]byte, error) {
			ctx, cancel := context.WithTimeout(ctx, agyTimeout)
			defer cancel()
			out, err := command.Run(ctx, agy, "", h.environ, []string{"usage", "--json"})
			if exit := (*command.ExitError)(nil); errors.As(err, &exit) {
				return nil, errors.New(exit.Message())
			}
			return out, err
		}
	}
	for name, acct := range cfg.Account {
		var run quota.Runner
		switch {
		case len(acct.UsageCommand) > 0:
			run = quota.CommandRunner(acct.UsageCommand, h.lookPath, h.environ)
		case len(acct.TokenCommand) > 0:
			run = quota.TokenRunner(acct.TokenCommand, h.lookPath, h.environ, &http.Client{}, h.usage)
		default:
			continue
		}
		if m.Claude == nil {
			m.Claude = map[string]quota.Runner{}
		}
		m.Claude[name] = run
	}
	return m
}

// hostTools are the host's programs, found on PATH. One not found is fine until a tool needs it: jj
// for a jj vault or project, git for a git project, gh for refresh (which reports it missing, per
// item), rex to refresh, send or dispatch. The work of a project of cfg with an identity runs them under it.
func hostTools(cfg config.Config, h host) hosttools.Tools {
	at := hosttools.Programs{JJ: h.path("jj"), Git: h.path("git"), GH: h.path("gh")}
	under := func(who identity.Identity, repo string) hosttools.Tools {
		t := at.Under(who, h.environ, repo)
		t.Rex = rex.New(h.path("rex"), h.environ)
		return t
	}
	ht := under(identity.Identity{}, "")
	ht.ForProject = func(repo string) hosttools.Tools {
		if who := cfg.IdentityOf(repo); !who.Default() {
			return under(who, repo)
		}
		return ht
	}
	return ht
}

// deps are the tools' dependencies, from the configuration and the host.
func deps(cfg config.Config, h host) tools.Deps {
	ht := hostTools(cfg, h)
	away := machines(cfg, h, ht)
	var wrote func(string)
	if h.wake != nil {
		wrote = h.wake.wrote
	}
	return tools.Deps{Wrote: wrote, Config: cfg, Meter: quotaMeter(cfg, h), Now: h.now, Host: ht,
		GHCache:  ghcache.Open(cacheDir(h.getenv, h.home), ghcache.DefaultMaxAge, nil),
		CacheDir: cacheDir(h.getenv, h.home),
		StateDir: stateDir(h, "quartermaster", "worklog"),
		Ritual:   ritualRunner(h), Act: ritualAction(h), Capture: capture(h), Exe: h.exe, ClosingFlags: closingFlags(cfg, h), Home: h.home,
		Linear:   tracker.NewLinear(&http.Client{Timeout: time.Minute}, tracker.LinearEndpoint, linearKeys(cfg, h)),
		Jira:     tracker.NewJira(&http.Client{Timeout: time.Minute}, jiraSites(cfg, h)),
		Beadwork: beadwork(cfg, h), Environment: runEnvironment(cfg, h, ht, vmPaths(h, ht), away), Machines: away, Format: formatter(h),
		PublisherDir: stateDir(h, "quartermaster", "worklog", "publisher"), TempDir: h.tmp, Decisions: decisionModule(cfg, h)}
}

// closingFlags returns cfg.Flags when the loaded vault differs from the default config's, so
// prompted unsandboxed agents are steered to `worklog note` instead of the default MCP server
// (spec §9.1). With no flags, or when the target vault matches the default config's (as plain
// `worklog dash` passes --vault for the repo it loaded), it returns zero.
func closingFlags(cfg config.Config, h host) config.Flags {
	if cfg.Flags == (config.Flags{}) || defaultVaultMatches(cfg, h) {
		return config.Flags{}
	}
	return cfg.Flags
}

// defaultVaultMatches reports whether the default config loads and names the same vault
// directory as cfg.
func defaultVaultMatches(cfg config.Config, h host) bool {
	if cfg.Vault.Repo == "" {
		return false
	}
	def, err := config.Load(config.Options{
		Home:        h.home,
		DefaultPath: defaultConfigPath(h.getenv, h.home),
		NoCheckouts: true,
	})
	if err != nil || def.Vault.Repo == "" {
		return false
	}
	return qmsend.SameDir(filepath.Join(cfg.Vault.Repo, cfg.Vault.Dir), filepath.Join(def.Vault.Repo, def.Vault.Dir))
}

// stateDir is elem joined under $XDG_STATE_HOME, else ~/.local/state; "" when neither is
// absolute.
func stateDir(h host, elem ...string) string {
	base := h.getenv("XDG_STATE_HOME")
	if !filepath.IsAbs(base) && h.home != "" {
		base = filepath.Join(h.home, ".local", "state")
	}
	if !filepath.IsAbs(base) {
		return ""
	}
	return filepath.Join(append([]string{base}, elem...)...)
}

// runEnvironment is where sandboxed runs work (ADR 0032), each in the environment its project names:
// playpen's, its command found on PATH, nix, the worklog's sandbox state under $XDG_STATE_HOME, else ~/.local/state, and playpen's
// own agent state directories under the same base, as playpen derives them.
func runEnvironment(cfg config.Config, h host, ht hosttools.Tools, vms vm.Paths, away map[string]machine.Machine) environment.Environments {
	return environments(cfg, ht, func(command string) sandbox.Paths {
		return sandbox.Paths{Exe: h.path(command), Nix: h.path("nix"), Home: h.home,
			Dir: stateDir(h, "quartermaster", "worklog", "sandbox"), Agents: stateDir(h, "playpen", "agents")}
	}, vms, away, h.tmp)
}

// environments are cfg's environments of every kind, their programs where at and vms say, and that of the
// runs on each machine of away, whose work comes in through temp.
func environments(cfg config.Config, ht hosttools.Tools, at func(command string) sandbox.Paths, vms vm.Paths, away map[string]machine.Machine, temp string) environment.Environments {
	set := sandbox.Environments(cfg, ht, at, away, temp)
	maps.Copy(set.ByName, vm.Environments(cfg, vms))
	return set
}

// machines are cfg's machines that are not this one, each reached through rex by its label. A copy one
// could not clean up after itself is said on standard error: it holds what a command was given, and a
// token may be in it.
func machines(cfg config.Config, h host, ht hosttools.Tools) map[string]machine.Machine {
	out := map[string]machine.Machine{}
	locks := cmp.Or(stateDir(h, "quartermaster", "worklog", "machines"), h.tmp)
	for name, m := range cfg.Machine {
		if m.Rex != "" {
			out[name] = machine.Remote(ht.Rex, m.Rex, h.tmp, filepath.Join(locks, url.PathEscape(m.Rex)+".lock"), func(err error) {
				_, _ = fmt.Fprintln(os.Stderr, "worklog:", err)
			})
		}
	}
	return out
}

// vmPaths is where the vm environments find their programs, on PATH, and keep their state.
func vmPaths(h host, ht hosttools.Tools) vm.Paths {
	return vm.Paths{Tart: h.path("tart"), SSH: h.path("ssh"), Nix: h.path("nix"), Git: h.path("git"), Host: ht,
		Dir: stateDir(h, "quartermaster", "worklog", "vm"), Home: h.home}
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

// formatter runs a project's formatter for the publisher: argv[0] looked up on PATH, in dir, in
// this process's environment.
func formatter(h host) func(context.Context, string, []string) error {
	return func(ctx context.Context, dir string, argv []string) error {
		path, err := h.lookPath(argv[0])
		if err != nil {
			return err
		}
		_, err = command.Run(ctx, path, dir, h.environ, argv[1:])
		return err
	}
}

// ritualAction runs a ritual's action (ADR 0019) in the terminal main was started in, in dir when it is
// not "": argv[0] looked up on PATH, the standard streams this process's own, so the developer can answer it.
// `worklog ritual --run` and `worklog review`, for tuicr, call it, in the tab the developer's click opened.
func ritualAction(h host) func(context.Context, string, []string) error {
	return func(ctx context.Context, dir string, argv []string) error {
		path, err := h.lookPath(argv[0])
		if err != nil {
			return err
		}
		cmd := exec.CommandContext(ctx, path, argv[1:]...)
		cmd.Dir, cmd.Env = dir, h.environ
		cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
		return cmd.Run()
	}
}

// capture runs argv, looked up on PATH, in this process's environment, and returns its standard
// output: tuicr's comments. A program not found names itself, as review.command does.
func capture(h host) func(context.Context, []string) ([]byte, error) {
	return func(ctx context.Context, argv []string) ([]byte, error) {
		path, err := h.lookPath(argv[0])
		if err != nil {
			return nil, err
		}
		out, err := command.Run(ctx, path, "", h.environ, argv[1:])
		if exit := (*command.ExitError)(nil); errors.As(err, &exit) {
			return nil, fmt.Errorf("%s exited non-zero: %s", argv[0], exit.Message())
		}
		return out, err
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

// jiraSites are how the Jira sites in cfg are reached: each runs its api_token_command at most once,
// when a Jira call first needs the token (tracker.JiraToken).
func jiraSites(cfg config.Config, h host) map[string]tracker.JiraSite {
	sites := make(map[string]tracker.JiraSite, len(cfg.Jira))
	for name, j := range cfg.Jira {
		argv := j.APITokenCommand
		sites[name] = tracker.JiraSite{URL: tracker.JiraURL(name), Email: j.Email, Trusted: j.Trusted(), Token: tracker.JiraToken(name, func(ctx context.Context) ([]byte, error) {
			path, err := h.lookPath(argv[0])
			if err != nil {
				return nil, err
			}
			return command.Run(ctx, path, "", h.environ, argv[1:])
		})}
	}
	return sites
}

// jump focuses a pane in rex (ADR 0014): the one an item's marker records, or one named by id,
// or, with --back, where focus was before. It is a CLI verb only, for the user's own terminal.
func jump(args []string, stdout, stderr io.Writer, h host) int {
	var date, machine string
	var back bool
	cfg, rest, err := configFlagsWith("jump", args, stderr, h, func(fs *flag.FlagSet) {
		fs.StringVar(&date, "date", "", "the date of the note holding the item, YYYY-MM-DD; today when absent")
		fs.StringVar(&machine, "machine", "", "the configured machine a pane id is on; this one when absent")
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
		out, err = deps(cfg, h).Jump(context.Background(), date, machine, target, back)
	}
	if err == nil {
		did := "focused"
		switch {
		case out.Unfocused != "":
			did = "not focused:"
		case out.Machine == "":
			out.Item = "" // its pane alone, as ever
		}
		_, err = fmt.Fprintln(stdout, did, out)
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
	h.wake = nil // the server's tools are the agents', not the developer's
	s, err := newServeServer(cfg, stderr, h)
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
	if code, ok := noteHelp(args, stdout, stderr); ok {
		return code
	}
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
		if errors.Is(err, tools.ErrUnknownField) {
			_, _ = fmt.Fprintf(stderr, "see worklog note %s --help\n", rest[0])
		}
		return 1
	}
	return 0
}
