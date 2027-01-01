package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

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
// content changes, keeping the last good value and the load error when a reload fails.
type liveConfig[T any] struct {
	mu    sync.Mutex
	watch *config.FileWatch
	load  func() (T, error)
	cur   T
	err   error
}

func newLiveConfig[T any](path string, initial T, load func() (T, error)) *liveConfig[T] {
	return &liveConfig[T]{watch: config.NewFileWatch(path), load: load, cur: initial}
}

func (l *liveConfig[T]) check() (cur T, changed bool, err error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.watch.Changed() {
		return l.cur, false, l.err
	}
	next, err := l.load()
	if err != nil {
		l.err = err
		return l.cur, false, l.err
	}
	l.cur, l.err = next, nil
	return l.cur, true, nil
}

func (l *liveConfig[T]) current() T {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.cur
}

// dashSnapshot builds the configuration-dependent subset of dash.Options from cfg.
func dashSnapshot(cfg config.Config, h host) dash.Reloaded {
	d := deps(cfg, h)
	flags := cfg.Flags
	flags.Vault = cfg.Vault.Repo
	return dash.Reloaded{
		Read:    d.DashboardView,
		Sources: d.DashboardSources(),
		Diff:    d.RefusedDiff,
		Vault:   filepath.Join(cfg.Vault.Repo, cfg.Vault.Dir),
		Flags:   flags,
	}
}

// dashReloader returns the Reload callback for worklog dash, rebuilding environments, machines,
// surfaces and view dependencies whenever the configuration file changes.
func dashReloader(cfg config.Config, h host, initial dash.Reloaded) func() (dash.Reloaded, bool, error) {
	opts := reloadOptions(cfg, h)
	live := newLiveConfig(cfg.File, initial, func() (dash.Reloaded, error) {
		next, err := loadConfig(opts, h, io.Discard)
		if err != nil {
			return dash.Reloaded{}, err
		}
		if err := next.CheckSurface(config.Terminal); err != nil {
			return dash.Reloaded{}, err
		}
		if next.Vault.Repo == "" {
			return dash.Reloaded{}, errors.New("vault.repo is not set: set it in worklog.toml or pass --vault")
		}
		return dashSnapshot(next, h), nil
	})
	return live.check
}

// newServeServer builds the MCP server for `worklog serve`, reloading configuration when its file
// changes (keeping the last good configuration on error) and warning on tool calls and stderr when
// a reload fails or the program path now points elsewhere.
func newServeServer(cfg config.Config, stderr io.Writer, h host) (*mcp.Server, error) {
	opts := reloadOptions(cfg, h)
	live := newLiveConfig(cfg.File, deps(cfg, h), func() (tools.Deps, error) {
		next, err := loadConfig(opts, h, stderr)
		if err != nil {
			return tools.Deps{}, err
		}
		return deps(next, h), nil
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
