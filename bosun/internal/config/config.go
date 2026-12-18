// Package config loads bosun's configuration (docs/bosun.md): built-in defaults, then the
// user's bosun.toml, then the --config flag, later sources winning.
//
// The package reads neither the environment nor the cwd: main resolves the default path and
// passes it in Options.
package config

import (
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/BurntSushi/toml"

	"github.com/firefly-engineering/quartermaster/internal/tracker"
)

// Config is bosun.toml.
type Config struct {
	Projects map[string]Project `toml:"projects"` // keyed by owner/repo
	Filter   *Filter            `toml:"filter"`   // every project's, unless it has its own
	Worklog  Worklog            `toml:"worklog"`
	Dispatch *Limits            `toml:"dispatch"` // the global cap; required once a project has a dispatch table
	// Linear is each Linear workspace bosun calls, by URL key: its API key's command.
	Linear map[string]LinearWorkspace `toml:"linear"`
}

// Project is one project's entry in bosun.toml.
type Project struct {
	Linear    *LinearSource `toml:"linear"`
	AutoMerge *AutoMerge    `toml:"auto_merge"`
	Filter    *Filter       `toml:"filter"` // replaces the top-level filter whole
	Dispatch  *Dispatch     `toml:"dispatch"`
}

// Worklog is how bosun runs the worklog's CLI. Neither key has a developer-specific default.
type Worklog struct {
	Command string `toml:"command"` // the executable, absolute or a name looked up on PATH; "worklog" when empty
	Config  string `toml:"config"`  // its --config file, absolute; the worklog's own default when empty
}

// WorklogCommand is the default Worklog.Command.
const WorklogCommand = "worklog"

// validate reports why c is not a configuration.
func (c Config) validate() error {
	var errs []error
	if f := c.Filter; f != nil {
		if err := f.validate(); err != nil {
			errs = append(errs, fmt.Errorf("filter.%w", err))
		}
	}
	for _, repo := range slices.Sorted(maps.Keys(c.Projects)) {
		if !tracker.ValidRepo(repo) {
			errs = append(errs, fmt.Errorf("projects.%q: want owner/repo", repo))
			continue
		}
		if l := c.Projects[repo].Linear; l != nil {
			if err := l.validate(); err != nil {
				errs = append(errs, fmt.Errorf("projects.%q.linear: %w", repo, err))
			}
		}
		if f := c.Projects[repo].Filter; f != nil {
			if err := f.validate(); err != nil {
				errs = append(errs, fmt.Errorf("projects.%q.filter.%w", repo, err))
			}
		}
		if d := c.Projects[repo].Dispatch; d != nil {
			if err := d.validate(); err != nil {
				errs = append(errs, fmt.Errorf("projects.%q.dispatch: %w", repo, err))
			}
			if l := c.Projects[repo].Linear; l != nil {
				ws, _, _ := strings.Cut(l.Team, "/")
				if _, ok := c.Linear[ws]; !ok {
					errs = append(errs, fmt.Errorf("projects.%q.dispatch: its Linear team %q needs a [linear.%s] with api_key_command", repo, l.Team, ws))
				}
			}
		}
		if am := c.Projects[repo].AutoMerge; am != nil {
			if err := am.validate(); err != nil {
				errs = append(errs, fmt.Errorf("projects.%q.auto_merge.%w", repo, err))
			}
			// Auto-merge reads a Linear-dispatched PR's issue labels, so it needs the key.
			if l := c.Projects[repo].Linear; l != nil {
				ws, _, _ := strings.Cut(l.Team, "/")
				if _, ok := c.Linear[ws]; !ok {
					errs = append(errs, fmt.Errorf("projects.%q.auto_merge: its Linear team %q needs a [linear.%s] with api_key_command", repo, l.Team, ws))
				}
			}
		}
	}
	if c.Dispatch != nil && c.Dispatch.Max < 1 {
		errs = append(errs, errors.New("dispatch.max: want 1 or more"))
	}
	if c.Dispatch != nil && c.Dispatch.MaxInReview != nil && *c.Dispatch.MaxInReview < 1 {
		errs = append(errs, errors.New("dispatch.max_in_review: want 1 or more"))
	}
	if c.Dispatch == nil && slices.ContainsFunc(slices.Collect(maps.Values(c.Projects)), func(p Project) bool { return p.Dispatch != nil }) {
		errs = append(errs, errors.New("dispatch.max is required, the global cap, once a project has a dispatch table"))
	}
	for _, ws := range slices.Sorted(maps.Keys(c.Linear)) {
		if err := c.Linear[ws].validate(); err != nil {
			errs = append(errs, fmt.Errorf("linear.%q.%w", ws, err))
		}
	}
	if c.Worklog.Config != "" && !filepath.IsAbs(c.Worklog.Config) {
		errs = append(errs, fmt.Errorf("worklog.config %q is not an absolute path", c.Worklog.Config))
	}
	return errors.Join(errs...)
}

// Options are Load's inputs, all resolved by main.
type Options struct {
	DefaultPath string // the user file's default path; a missing file there is not an error
	Config      string // --config: replaces DefaultPath, and must exist
}

// Defaults returns the built-in configuration.
func Defaults() Config { return Config{} }

// Load layers the defaults and the user file. An unknown key in the file is an error.
func Load(opts Options) (Config, error) {
	cfg := Defaults()

	path, required := opts.DefaultPath, false
	if opts.Config != "" {
		path, required = opts.Config, true
	}
	if path == "" {
		return cfg, nil
	}
	if !filepath.IsAbs(path) {
		return Config{}, fmt.Errorf("config file %q is not an absolute path", path)
	}
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) && !required {
		return cfg, nil
	}
	if err != nil {
		return Config{}, err
	}
	md, err := toml.Decode(string(b), &cfg)
	if err != nil {
		return Config{}, fmt.Errorf("%s: %w", path, err)
	}
	var names []string
	for _, k := range md.Undecoded() {
		if !nativeLinear(k) {
			names = append(names, k.String())
		}
	}
	if len(names) > 0 {
		return Config{}, fmt.Errorf("%s: unknown key %s", path, strings.Join(names, ", "))
	}
	if err := cfg.validate(); err != nil {
		return Config{}, fmt.Errorf("%s: %w", path, err)
	}
	return cfg, nil
}
