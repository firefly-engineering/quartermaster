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
}

// Project is one project's entry in bosun.toml.
type Project struct {
	Linear *LinearSource `toml:"linear"`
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
	if keys := md.Undecoded(); len(keys) > 0 {
		names := make([]string, len(keys))
		for i, k := range keys {
			names[i] = k.String()
		}
		return Config{}, fmt.Errorf("%s: unknown key %s", path, strings.Join(names, ", "))
	}
	if err := cfg.validate(); err != nil {
		return Config{}, fmt.Errorf("%s: %w", path, err)
	}
	return cfg, nil
}

// validate checks every project's key and entries, in key order.
func (c Config) validate() error {
	for _, k := range slices.Sorted(maps.Keys(c.Projects)) {
		if !tracker.ValidRepo(k) {
			return fmt.Errorf("projects.%q: want owner/repo", k)
		}
		if l := c.Projects[k].Linear; l != nil {
			if err := l.validate(); err != nil {
				return fmt.Errorf("projects.%q.linear: %w", k, err)
			}
		}
	}
	return nil
}
