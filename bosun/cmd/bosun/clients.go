package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"time"

	"github.com/firefly-engineering/quartermaster/bosun/internal/config"
	ticker "github.com/firefly-engineering/quartermaster/bosun/internal/tick"
	"github.com/firefly-engineering/quartermaster/bosun/internal/worklog"
	"github.com/firefly-engineering/quartermaster/internal/command"
	"github.com/firefly-engineering/quartermaster/internal/identity"
	"github.com/firefly-engineering/quartermaster/internal/private"
	"github.com/firefly-engineering/quartermaster/internal/quota"
	"github.com/firefly-engineering/quartermaster/internal/rex"
	"github.com/firefly-engineering/quartermaster/internal/tracker"
)

// clients are the programs and services of a tick over cfg, each program looked up on PATH once
// and run with h's environment. One that is missing fails only what needs it, so it is told in the
// clients and is no error here. The commands cfg names for a secret or an account's usage are
// looked up when they run, which a tick may never do.
func clients(cfg config.Config, h host) ticker.Clients {
	c := ticker.Clients{
		Git:      private.GitRunner(h.path("git"), h.environ),
		Beadwork: private.BeadworkRunner(h.path("bw"), h.environ),
		Meter:    quotaMeter(cfg, h),
		IsDir:    h.isDir,
		Now:      h.nowTime,
	}
	if gh, err := h.lookPath("gh"); err != nil {
		c.GitHubErr = err
	} else {
		c.GitHub = runner(gh, h.environ)
		c.GitHubAs = func(who identity.Identity) tracker.Runner {
			return who.Runner(runner(gh, who.Environ(h.environ)))
		}
	}
	if path, err := h.lookPath("rex"); err == nil {
		c.Rex = rex.New(path, h.environ)
	}
	c.Worklog, c.WorklogErr = worklogClient(cfg, h)
	if len(cfg.Linear) > 0 {
		c.Linear = tracker.NewLinear(&http.Client{Timeout: time.Minute}, h.linear, linearKeys(cfg, h))
	}
	if len(cfg.Jira) > 0 {
		c.Jira = tracker.NewJira(&http.Client{Timeout: time.Minute}, jiraSites(cfg, h))
	}
	return c
}

// path is the executable name found on PATH, "" when it is not.
func (h host) path(name string) string {
	p, _ := h.lookPath(name)
	return p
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

// jiraSites are how the Jira sites in cfg are reached: each runs its api_token_command at most once,
// when a Jira call first needs the token (tracker.JiraToken), as the worklog's does.
func jiraSites(cfg config.Config, h host) map[string]tracker.JiraSite {
	sites := make(map[string]tracker.JiraSite, len(cfg.Jira))
	for name, s := range cfg.Jira {
		argv := s.APITokenCommand
		sites[name] = tracker.JiraSite{URL: h.jira(name), Email: s.Email, Token: tracker.JiraToken(name, func(ctx context.Context) ([]byte, error) {
			path, err := h.lookPath(argv[0])
			if err != nil {
				return nil, err
			}
			return command.Run(ctx, path, "", h.environ, argv[1:])
		})}
	}
	return sites
}

// agyTimeout bounds `agy usage --json`, which makes no model call.
const agyTimeout = 30 * time.Second

// quotaMeter reads each quota's usage for the quota hold (ADR 0020, ADR 0024): claude's from the
// worklog's cache directory, where `worklog quota record` keeps it (refreshed by an account's
// usage_command or token_command when configured), antigravity's from `agy usage --json` when agy is on PATH.
// [quota] pace_margin is the margin, and grace the floor.
func quotaMeter(cfg config.Config, h host) quota.Meter {
	m := quota.Meter{Dir: quota.CacheDir(h.getenv("XDG_CACHE_HOME"), h.home), Margin: cfg.Quota.PaceMargin, Grace: cfg.Quota.Grace, Now: h.nowTime}
	if agy, err := h.lookPath("agy"); err == nil {
		m.Agy = func(ctx context.Context) ([]byte, error) {
			ctx, cancel := context.WithTimeout(ctx, agyTimeout)
			defer cancel()
			return command.Run(ctx, agy, "", h.environ, []string{"usage", "--json"})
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
