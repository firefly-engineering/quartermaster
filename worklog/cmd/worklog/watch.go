package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/dash"
	"github.com/firefly-engineering/quartermaster/worklog/internal/server"
	"github.com/firefly-engineering/quartermaster/worklog/internal/tools"
)

// invokedPath is the path this worklog was found by (the symlink on PATH or the path it was
// invoked with, rather than /proc/self/exe's resolved target on Linux), falling back to h.exe.
func invokedPath(h host) string {
	var cand string
	if h.arg0 != "" {
		if strings.ContainsRune(h.arg0, os.PathSeparator) {
			cand = absolute(h.arg0, h.cwd)
		} else if h.lookPath != nil {
			if p, err := h.lookPath(h.arg0); err == nil && p != "" {
				cand = absolute(p, h.cwd)
			}
		}
	}
	if cand != "" {
		if fi, err := os.Stat(cand); err == nil {
			if h.exe == "" {
				return cand
			}
			if exeFI, err := os.Stat(h.exe); err != nil || os.SameFile(fi, exeFI) {
				return cand
			}
		}
	}
	return h.exe
}

// reloadOptions reconstructs the config.Options that loaded cfg.
func reloadOptions(cfg config.Config, h host) config.Options {
	return config.Options{
		Home:        h.home,
		DefaultPath: defaultConfigPath(h.getenv, h.home),
		Config:      cfg.Flags.Config,
		Vault:       cfg.Flags.Vault,
	}
}

// loadConfig loads opts and runs verifyPrivate.
func loadConfig(opts config.Options, h host, stderr io.Writer) (config.Config, error) {
	cfg, err := config.Load(opts)
	if err != nil {
		return config.Config{}, err
	}
	if err := verifyPrivate(context.Background(), &cfg, h, stderr); err != nil {
		return config.Config{}, err
	}
	return cfg, nil
}

// liveConfig holds a value built from config.Config and rebuilds it whenever the config file's
// content changes, keeping the last good value and the load error when a reload fails. While a
// reload error is active, it also retries even with an unchanged digest, no faster than retryAfter,
// so failures outside the file (such as git in verifyPrivate or a checkout's .jj) clear once fixed.
// Once a config file has been loaded, a subsequent missing file is treated as a load failure so the
// last good configuration is kept.
type liveConfig[T any] struct {
	mu         sync.Mutex
	watch      *config.FileWatch
	now        func() time.Time
	retryAfter time.Duration
	load       func(requireFile bool) (config.Config, T, error)
	hadFile    bool
	cur        T
	err        error
	triedAt    time.Time
}

func newLiveConfig[T any](cfg config.Config, initial T, now func() time.Time, retryAfter time.Duration, load func(requireFile bool) (config.Config, T, error)) *liveConfig[T] {
	if now == nil {
		now = time.Now
	}
	return &liveConfig[T]{
		watch:      cfg.Watch(),
		now:        now,
		retryAfter: retryAfter,
		load:       load,
		hadFile:    cfg.FileLoaded(),
		cur:        initial,
	}
}

func (l *liveConfig[T]) check() (cur T, changed bool, err error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	fileChanged := l.watch.Changed()
	retry := l.err != nil && (l.retryAfter <= 0 || l.now().Sub(l.triedAt) >= l.retryAfter)
	if !fileChanged && !retry {
		return l.cur, false, l.err
	}
	l.triedAt = l.now()
	nextCfg, next, err := l.load(l.hadFile)
	if err != nil {
		l.err = err
		return l.cur, false, l.err
	}
	l.watch.Sync(nextCfg)
	if nextCfg.FileLoaded() {
		l.hadFile = true
	}
	l.cur, l.err = next, nil
	return l.cur, true, nil
}

func (l *liveConfig[T]) current() T {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.cur
}

// configWarnings formats non-fatal findings from loading cfg (currently disabled private trackers
// recorded in cfg.Projects.PrivateOff) in deterministic order.
func configWarnings(cfg config.Config) []string {
	if len(cfg.Projects.PrivateOff) == 0 {
		return nil
	}
	out := make([]string, 0, len(cfg.Projects.PrivateOff))
	for _, repo := range slices.Sorted(maps.Keys(cfg.Projects.PrivateOff)) {
		out = append(out, fmt.Sprintf("%s: %s", repo, cfg.Projects.PrivateOff[repo]))
	}
	return out
}

// dashSnapshot builds the configuration-dependent subset of dash.Options from cfg.
func dashSnapshot(cfg config.Config, h host) dash.Reloaded {
	d := deps(cfg, h)
	flags := cfg.Flags
	flags.Vault = cfg.Vault.Repo
	return dash.Reloaded{
		Read:     d.DashboardView,
		Sources:  d.DashboardSources(),
		Diff:     d.RefusedDiff,
		Vault:    filepath.Join(cfg.Vault.Repo, cfg.Vault.Dir),
		Flags:    flags,
		Warnings: configWarnings(cfg),
	}
}

// dashReloader returns the Reload callback for worklog dash, rebuilding environments, machines,
// surfaces and view dependencies whenever the configuration file changes.
func dashReloader(cfg config.Config, h host, initial dash.Reloaded) func() (dash.Reloaded, bool, error) {
	opts := reloadOptions(cfg, h)
	live := newLiveConfig(cfg, initial, h.now, dash.PollEvery, func(requireFile bool) (config.Config, dash.Reloaded, error) {
		o := opts
		o.RequireFile = requireFile
		next, err := loadConfig(o, h, io.Discard)
		if err != nil {
			return config.Config{}, dash.Reloaded{}, err
		}
		if err := next.CheckSurface(config.Terminal); err != nil {
			return config.Config{}, dash.Reloaded{}, err
		}
		if next.Vault.Repo == "" {
			return config.Config{}, dash.Reloaded{}, errors.New("vault.repo is not set: set it in worklog.toml or pass --vault")
		}
		return next, dashSnapshot(next, h), nil
	})
	return live.check
}

// newServeServer builds the MCP server for `worklog serve`, reloading configuration when its file
// changes (keeping the last good configuration on error) and warning on tool calls and stderr when
// a reload fails or the program path now points elsewhere.
func newServeServer(cfg config.Config, stderr io.Writer, h host) (*mcp.Server, error) {
	opts := reloadOptions(cfg, h)
	live := newLiveConfig(cfg, deps(cfg, h), h.now, dash.PollEvery, func(requireFile bool) (config.Config, tools.Deps, error) {
		o := opts
		o.RequireFile = requireFile
		next, err := loadConfig(o, h, stderr)
		if err != nil {
			return config.Config{}, tools.Deps{}, err
		}
		return next, deps(next, h), nil
	})
	prog := config.NewProgramWatch(invokedPath(h))
	s, err := server.New(version, tools.AllFrom(live.current)...)
	if err != nil {
		return nil, err
	}
	server.AddToolHook(s, serveBeforeCall(live, prog, stderr))
	return s, nil
}

// serveBeforeCall reloads config if its file changed and checks program freshness before each MCP
// tool call, logs newly active warnings once to stderr, and returns all active warnings to append
// to the tool result.
func serveBeforeCall(live *liveConfig[tools.Deps], prog *config.ProgramWatch, stderr io.Writer) func() []string {
	var mu sync.Mutex
	var lastLogged []string
	return func() []string {
		mu.Lock()
		defer mu.Unlock()
		_, _, cfgErr := live.check()
		var ws []string
		if prog.Changed() {
			ws = append(ws, "warning: "+config.RestartNotice)
		}
		if cfgErr != nil {
			ws = append(ws, "warning: config not reloaded (keeping previous config): "+cfgErr.Error())
		}
		if !slices.Equal(ws, lastLogged) {
			lastLogged = slices.Clone(ws)
			if stderr != nil {
				for _, w := range ws {
					_, _ = fmt.Fprintln(stderr, "worklog serve:", w)
				}
			}
		}
		return ws
	}
}
