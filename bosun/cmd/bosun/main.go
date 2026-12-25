// Command bosun feeds agents and merges on a timer, one pass at a time (docs/bosun.md). It is
// the second tool of the quartermaster suite (ADR 0009, ADR 0015).
//
// main is the one place that reads the process's environment and home; it resolves the config
// and state paths and passes them down.
package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"time"

	"github.com/firefly-engineering/quartermaster/bosun/internal/config"
	"github.com/firefly-engineering/quartermaster/bosun/internal/pace"
	ticker "github.com/firefly-engineering/quartermaster/bosun/internal/tick"
	"github.com/firefly-engineering/quartermaster/internal/quota"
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
	usage    string                       // Claude's usage endpoint
	isDir    func(string) bool            // whether a directory exists, for the checkouts of a wildcard's repos
	now      func() time.Time             // the clock; nil is time.Now
}

// tickHost is h as the tick takes it.
func (h host) tickHost() ticker.Host {
	return ticker.Host{Getenv: h.getenv, Home: h.home, Environ: h.environ, LookPath: h.lookPath,
		Linear: h.linear, Usage: h.usage, IsDir: h.isDir, Now: h.now}
}

func osHost() host {
	home, _ := os.UserHomeDir()
	return host{getenv: os.Getenv, home: home, environ: os.Environ(), lookPath: exec.LookPath, linear: tracker.LinearEndpoint, usage: quota.UsageEndpoint, isDir: isDir, now: time.Now}
}

func isDir(p string) bool {
	fi, err := os.Stat(p)
	return err == nil && fi.IsDir()
}

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr, osHost()))
}

func usage(stderr io.Writer) int {
	_, _ = fmt.Fprintln(stderr, "usage: bosun version\n"+
		"       bosun tick [--config <file>]\n"+
		"       bosun config check [--config <file>]")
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
	case "config":
		return configVerb(args[1:], stderr, h)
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

// nowTime is the current time from h.now, or time.Now when h.now is nil.
func (h host) nowTime() time.Time {
	if h.now != nil {
		return h.now()
	}
	return time.Now()
}

// loadConfig loads bosun.toml from cfgFile, or the default path when empty, with h's home.
func loadConfig(cfgFile string, h host) (config.Config, error) {
	if cfgFile != "" && !filepath.IsAbs(cfgFile) {
		return config.Config{}, fmt.Errorf("--config %q is not an absolute path", cfgFile)
	}
	return config.Load(config.Options{Home: h.home, DefaultPath: defaultConfigPath(h.getenv, h.home), Config: cfgFile})
}

// configVerb is `bosun config check [--config <file>]`: it loads the configuration as tick does,
// prints nothing and exits 0 when it loads, and prints the loader's error and exits 1 otherwise.
// It touches no state directory, worklog, checkout or network.
func configVerb(args []string, stderr io.Writer, h host) int {
	if len(args) == 0 || args[0] != "check" {
		return usage(stderr)
	}
	fs := flag.NewFlagSet("config check", flag.ContinueOnError)
	fs.SetOutput(stderr)
	cfgFile := fs.String("config", "", "the config file, instead of the default one")
	if err := fs.Parse(args[1:]); err != nil {
		return 2 // the flag package has said why
	}
	if fs.NArg() != 0 {
		return usage(stderr)
	}
	if _, err := loadConfig(*cfgFile, h); err != nil {
		_, _ = fmt.Fprintln(stderr, "bosun config check:", err)
		return 1
	}
	return 0
}

// tick runs one pass. With a [pace] table it first probes whether one is due (probe), and
// exits 0 having printed nothing when not. It takes the pass lock first: a pass that finds
// another running says so and exits 0, since the timer will fire again. Every tick writes a tick-start line first and a
// tick-end line last on stdout, on every path out (docs/bosun.md).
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
	start := h.nowTime()
	cfg, err := loadConfig(*cfgFile, h)
	why := ""
	dir := stateDir(h.home)
	var t *ticker.Tick // one for the probe and the passes: it holds the worklog client
	if err == nil {
		t = ticker.New(cfg, h.tickHost(), dir)
	}
	if err == nil && cfg.Pace != nil && dir != "" {
		reason := probe(context.Background(), cfg, t, dir, start)
		if reason == "" {
			return 0
		}
		why = " reason=" + reason
	}
	_, _ = fmt.Fprintf(stdout, "tick-start %s pid=%d%s\n", start.UTC().Format(time.RFC3339), os.Getpid(), why)
	code := 0
	if err == nil {
		err = t.Run(context.Background(), stdout)
	}
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "bosun tick:", err)
		code = 1
	}
	end := h.nowTime()
	_, _ = fmt.Fprintf(stdout, "tick-end %s duration=%s exit=%d\n", end.UTC().Format(time.RFC3339), end.Sub(start).Round(time.Millisecond), code)
	return code
}

// probe is why a full tick is due at now, or "" when none is (docs/bosun.md, "Pace"). It
// reads local state only: bosun's state directory and, through `worklog reports`, the records
// and the runs' directories. It takes no lock.
func probe(ctx context.Context, cfg config.Config, t *ticker.Tick, dir string, now time.Time) string {
	if pace.Pending(filepath.Join(dir, pace.WakeFile)) {
		return pace.Wake
	}
	st := pace.Load(filepath.Join(dir, pace.File))
	for id, hash := range t.Reports(ctx) {
		if st.Reports[id] != hash {
			return pace.Report
		}
	}
	active, idle, hold := cfg.Pace.Durations()
	return st.Due(now, active, idle, hold)
}
