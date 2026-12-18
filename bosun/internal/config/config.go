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

	"github.com/firefly-engineering/quartermaster/internal/private"
	"github.com/firefly-engineering/quartermaster/internal/projects"
	"github.com/firefly-engineering/quartermaster/internal/tracker"
)

// Config is bosun.toml.
type Config struct {
	// Projects is each opted-in project's entry, keyed by owner/repo: the owner/repo tables of
	// the file's projects table.
	Projects map[string]Project `toml:"-"`
	// ProjectsRoot is projects.root, the root of the checkouts, which every project has at
	// <root>/<owner>/<repo>, as the worklog's are. It is the same string beside the owner/repo
	// tables in the file's projects table, so no owner/repo is named root. `~` is expanded.
	ProjectsRoot string `toml:"-"`
	// PrivateOff is the projects whose private tracker main turned off at startup, by
	// owner/repo, each with why: its remote is not one of the checkout's (ADR 0017).
	PrivateOff map[string]string `toml:"-"`
	Filter     *Filter           `toml:"filter"` // every project's, unless it has its own
	Worklog    Worklog           `toml:"worklog"`
	Dispatch   *Limits           `toml:"dispatch"` // the global cap; required once a project has a dispatch table
	// Linear is each Linear workspace bosun calls, by URL key: its API key's command.
	Linear map[string]LinearWorkspace `toml:"linear"`
}

// Project is one project's entry in bosun.toml.
type Project struct {
	Linear    *LinearSource `toml:"linear"`
	AutoMerge *AutoMerge    `toml:"auto_merge"`
	Filter    *Filter       `toml:"filter"` // replaces the top-level filter whole
	Dispatch  *Dispatch     `toml:"dispatch"`
	// Private is the project's private tracker (ADR 0017): its beadwork branch's remote. Nil
	// when it has none. Load checks the name; main checks the URL (private.Verify).
	Private *private.Config `toml:"private"`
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
		if pr := c.Projects[repo]; pr.Private != nil {
			if err := pr.Private.Validate(); err != nil {
				errs = append(errs, fmt.Errorf("projects.%q.private: %w", repo, err))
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
	Home        string // home directory `~` expands to; empty makes any `~` an error
	DefaultPath string // the user file's default path; a missing file there is not an error
	Config      string // --config: replaces DefaultPath, and must exist
}

// Defaults returns the built-in configuration.
func Defaults() Config { return Config{ProjectsRoot: projects.DefaultRoot} }

// Checkout is the main checkout of repo, an owner/repo: <projects.root>/<owner>/<repo>.
func (c Config) Checkout(repo string) string { return projects.Checkout(c.ProjectsRoot, repo) }

// Load layers the defaults and the user file. An unknown key in the file is an error.
func Load(opts Options) (Config, error) {
	cfg, err := load(opts)
	if err != nil {
		return Config{}, err
	}
	if cfg.ProjectsRoot, err = projects.Expand(cfg.ProjectsRoot, opts.Home); err != nil {
		return Config{}, fmt.Errorf("projects.root: %w", err)
	}
	return cfg, nil
}

func load(opts Options) (Config, error) {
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
	// The projects table holds the root string beside owner/repo tables, so it is decoded key by
	// key; the other tables decode into cfg in place.
	file := struct {
		Projects map[string]toml.Primitive   `toml:"projects"`
		Filter   **Filter                    `toml:"filter"`
		Worklog  *Worklog                    `toml:"worklog"`
		Dispatch **Limits                    `toml:"dispatch"`
		Linear   *map[string]LinearWorkspace `toml:"linear"`
	}{Filter: &cfg.Filter, Worklog: &cfg.Worklog, Dispatch: &cfg.Dispatch, Linear: &cfg.Linear}
	md, err := toml.Decode(string(b), &file)
	if err != nil {
		return Config{}, fmt.Errorf("%s: %w", path, err)
	}
	for _, key := range slices.Sorted(maps.Keys(file.Projects)) {
		if key == "root" {
			if err := md.PrimitiveDecode(file.Projects[key], &cfg.ProjectsRoot); err != nil {
				return Config{}, fmt.Errorf("%s: projects.root: %w", path, err)
			}
			continue
		}
		var p Project
		if err := md.PrimitiveDecode(file.Projects[key], &p); err != nil {
			return Config{}, fmt.Errorf("%s: projects.%q: %w", path, key, err)
		}
		if cfg.Projects == nil {
			cfg.Projects = map[string]Project{}
		}
		cfg.Projects[key] = p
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
