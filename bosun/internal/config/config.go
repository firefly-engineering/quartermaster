// Package config loads bosun's configuration (docs/bosun.md): built-in defaults, then the
// user's bosun.toml, then the --config flag, later sources winning. [Config.Expand] turns
// `projects."<owner>/*"` tables into projects each tick.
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
	"github.com/firefly-engineering/quartermaster/internal/quota"
	"github.com/firefly-engineering/quartermaster/internal/tracker"
)

// Config is bosun.toml.
type Config struct {
	// Projects is each opted-in project's entry, keyed by owner/repo: the owner/repo tables of
	// the file's projects table.
	Projects map[string]Project `toml:"-"`
	// Wildcards is each owner's entry, keyed by owner: the <owner>/* tables, which opt in every
	// unarchived repo of the owner. [Config.Expand] turns them into Projects each tick.
	Wildcards map[string]Project `toml:"-"`
	// FromWildcard names, for each repo [Config.Expand] added to Projects, the owner of the
	// wildcard it came from, so a pass can list the issues of all of an owner's repos at once.
	// Empty on a loaded config, and for an explicit project.
	FromWildcard map[string]string `toml:"-"`
	// ProjectsRoot is projects.root, the root of the checkouts, which every project has at
	// <root>/<owner>/<repo>, as the worklog's are. It is the same string beside the owner/repo
	// tables in the file's projects table, so no owner/repo is named root. `~` is expanded.
	ProjectsRoot string `toml:"-"`
	// PrivateOff is the projects whose private tracker the tick turned off, by
	// owner/repo, each with why: its remote is not one of the checkout's (ADR 0017).
	PrivateOff map[string]string `toml:"-"`
	// NeedsLabelPrefix starts an issue's label that adds a need to its project's (vocab.Needs, ADR
	// 0033), "" for none. It is not a bosun.toml key: the tick sets it from `worklog note projects`.
	NeedsLabelPrefix string  `toml:"-"`
	Filter           *Filter `toml:"filter"` // every project's, unless it has its own
	Worklog          Worklog `toml:"worklog"`
	Backoff          Backoff `toml:"backoff"`
	Dispatch         *Limits `toml:"dispatch"` // the global cap; required once a project has a dispatch table
	Pace             *Pace   `toml:"pace"`     // nil runs a full tick at every firing
	// Linear is each Linear workspace bosun calls, by URL key: its API key's command.
	Linear map[string]LinearWorkspace `toml:"linear"`
	// Jira is each Jira Cloud site bosun calls, by name: its account's email and API token's command.
	Jira    map[string]JiraSite `toml:"jira"`
	GitHub  GitHub              `toml:"github"`
	Quota   Quota               `toml:"quota"`
	Account map[string]Account  `toml:"account"` // keyed by account name (ADR 0020, ADR 0025)
	Triage  Triage              `toml:"triage"`
}

// Project is one project's entry in bosun.toml.
type Project struct {
	// Linear says which Linear issues belong to the project. It is not a bosun.toml key: the
	// worklog's config declares it (projects."o/r".linear), and the tick sets it from `worklog note
	// projects` through [Config.ResolveLinear]. Nil before that, and for a project with none.
	Linear *LinearSource `toml:"-"`
	// MovedLinear is the key's old home, which load refuses.
	MovedLinear movedLinear `toml:"linear"`
	// Jira says which Jira tickets belong to the project, from the worklog's config as Linear is
	// ([Config.ResolveJira]). A project has one of the two at most.
	Jira *JiraSource `toml:"-"`
	// MovedJira is a copy of the key, which load refuses.
	MovedJira movedJira  `toml:"jira"`
	AutoMerge *AutoMerge `toml:"auto_merge"`
	Filter    *Filter    `toml:"filter"` // replaces the top-level filter whole
	Dispatch  *Dispatch  `toml:"dispatch"`
	// Triage opts the project into the triage pass (docs/bosun.md), off by default. It needs a
	// dispatch table, whose caps hold the triage agents too.
	Triage bool `toml:"triage"`
	// Private is the project's private tracker (ADR 0017): its beadwork branch's remote. Nil
	// when it has none. Load checks the name; the tick checks the URL (private.Verify).
	Private *private.Config `toml:"private"`
	// Environment is the environment the project's runs work in, by its name in the worklog's config
	// (ADR 0032), "" for none. It is not a bosun.toml key: the tick sets it from `worklog note
	// projects` through [Config.ResolveEnvironments].
	Environment string `toml:"-"`
	// EnvironmentPerRun is whether each run gets one of several environments, so that Environment speaks for no
	// one run. It is not a bosun.toml key: the tick sets it as it does Environment.
	EnvironmentPerRun bool `toml:"-"`
	// Elsewhere is whether the project's runs may go to another machine than the worklog's (ADR 0033). It
	// is not a bosun.toml key: the tick sets it as it does Environment.
	Elsewhere bool `toml:"-"`
	// Accounts is the project's perimeter (ADR 0024): the accounts its work may use. It is not
	// a bosun.toml key: the worklog's config declares it, and the tick sets it from `worklog note
	// projects` through [Config.ResolveAccounts]. Nil before that (unrestricted).
	Accounts []string `toml:"-"`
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
			errs = append(errs, fmt.Errorf("projects.%q: %s", repo, wantKey))
			continue
		}
		errs = append(errs, c.validateProject(repo, c.Projects[repo])...)
	}
	for _, owner := range slices.Sorted(maps.Keys(c.Wildcards)) {
		errs = append(errs, c.validateProject(owner+"/*", c.Wildcards[owner])...)
	}
	if c.Dispatch != nil && c.Dispatch.Max < 1 {
		errs = append(errs, errors.New("dispatch.max: want 1 or more"))
	}
	if c.Dispatch != nil && c.Dispatch.MaxInReview != nil && *c.Dispatch.MaxInReview < 1 {
		errs = append(errs, errors.New("dispatch.max_in_review: want 1 or more"))
	}
	if c.Dispatch != nil && c.Dispatch.BatchMax != nil && *c.Dispatch.BatchMax < 2 {
		errs = append(errs, errors.New("dispatch.batch_max: want 2 or more"))
	}
	if c.Dispatch != nil && c.Dispatch.SoloLabel != nil {
		if l := *c.Dispatch.SoloLabel; l != "" {
			if err := tracker.CheckLabel(l); err != nil {
				errs = append(errs, fmt.Errorf("dispatch.solo_label: %w", err))
			}
		}
	}
	if c.Dispatch == nil && slices.ContainsFunc(slices.Concat(slices.Collect(maps.Values(c.Projects)), slices.Collect(maps.Values(c.Wildcards))),
		func(p Project) bool { return p.Dispatch != nil }) {
		errs = append(errs, errors.New("dispatch.max is required, the global cap, once a project has a dispatch table"))
	}
	if c.Dispatch != nil && c.Dispatch.StaleAfter != "" && c.Dispatch.Stale() <= 0 {
		errs = append(errs, fmt.Errorf("dispatch.stale_after %q: want a positive duration such as \"30m\"", c.Dispatch.StaleAfter))
	}
	for _, ws := range slices.Sorted(maps.Keys(c.Linear)) {
		if err := c.Linear[ws].validate(); err != nil {
			errs = append(errs, fmt.Errorf("linear.%q.%w", ws, err))
		}
	}
	for _, site := range slices.Sorted(maps.Keys(c.Jira)) {
		if err := c.Jira[site].validate(); err != nil {
			errs = append(errs, fmt.Errorf("jira.%q.%w", site, err))
		}
	}
	if c.Pace != nil {
		if err := c.Pace.validate(); err != nil {
			errs = append(errs, fmt.Errorf("pace.%w", err))
		}
	}
	if err := c.Backoff.validate(); err != nil {
		errs = append(errs, fmt.Errorf("backoff.%w", err))
	}
	if err := c.GitHub.validate(); err != nil {
		errs = append(errs, fmt.Errorf("github.%w", err))
	}
	if err := c.Triage.validate(); err != nil {
		errs = append(errs, fmt.Errorf("triage.%w", err))
	}
	if err := c.Quota.validate(); err != nil {
		errs = append(errs, fmt.Errorf("quota.%w", err))
	}
	for _, name := range slices.Sorted(maps.Keys(c.Account)) {
		if err := c.Account[name].validate(); err != nil {
			errs = append(errs, fmt.Errorf("account.%q.%w", name, err))
		}
	}
	if c.Worklog.Config != "" && !filepath.IsAbs(c.Worklog.Config) {
		errs = append(errs, fmt.Errorf("worklog.config %q is not an absolute path", c.Worklog.Config))
	}
	return errors.Join(errs...)
}

// ResolveLinear sets each project's Linear source from byRepo, the worklog's mapping by owner/repo,
// and checks it: a well-formed team, and for a project that has a dispatch or an auto_merge table
// a [linear.<workspace>] to hold the workspace's key. A repo of byRepo that is no project here is
// left out; a project with no entry has none. Every problem is reported, joined.
func (c *Config) ResolveLinear(byRepo map[string]LinearSource) error {
	var errs []error
	for _, repo := range slices.Sorted(maps.Keys(c.Projects)) {
		pr := c.Projects[repo]
		pr.Linear = nil
		if l, ok := byRepo[repo]; ok {
			if err := l.validate(); err != nil {
				errs = append(errs, fmt.Errorf("worklog projects.%q.linear: %w", repo, err))
				continue
			}
			pr.Linear = &l
			ws, _, _ := strings.Cut(l.Team, "/")
			if _, ok := c.Linear[ws]; !ok {
				for _, use := range []struct {
					on   bool
					name string
				}{{pr.Dispatch != nil, "dispatch"}, {pr.AutoMerge != nil, "auto_merge"}} {
					if use.on {
						errs = append(errs, fmt.Errorf("projects.%q.%s: its Linear team %q (from the worklog) needs a [linear.%s] with api_key_command", repo, use.name, l.Team, ws))
					}
				}
			}
		}
		c.Projects[repo] = pr
	}
	return errors.Join(errs...)
}

// ResolveAccounts sets each project's effective perimeter from accountsFor, which returns the
// accounts repo may use (from `worklog note projects`), or nil when unknown.
func (c *Config) ResolveAccounts(accountsFor func(repo string) []string) {
	for repo, pr := range c.Projects {
		pr.Accounts = slices.Clone(accountsFor(repo))
		c.Projects[repo] = pr
	}
}

// ResolveEnvironments sets each project's environment from environmentOf, which returns the name of
// the one repo's runs work in (from `worklog note projects`), "" for none, whether each run gets one of several,
// which perRun returns, and whether they may go to another machine, which elsewhere does.
func (c *Config) ResolveEnvironments(environmentOf func(repo string) string, perRun, elsewhere func(repo string) bool) {
	for repo, pr := range c.Projects {
		pr.Environment, pr.EnvironmentPerRun, pr.Elsewhere = environmentOf(repo), perRun(repo), elsewhere(repo)
		c.Projects[repo] = pr
	}
}

// ResolveAccountKinds checks every [account.<name>] against kinds, the worklog's map of account
// name to harness kind: every account must be drawn on by a configured harness, and usage_command and
// token_command are valid only for kind claude. When kinds is empty (as with an older worklog that did not
// report it) nothing is checked.
func (c Config) ResolveAccountKinds(kinds map[string]string) error {
	if len(kinds) == 0 {
		return nil
	}
	var errs []error
	for _, name := range slices.Sorted(maps.Keys(c.Account)) {
		kind, ok := kinds[name]
		if !ok {
			errs = append(errs, fmt.Errorf("account.%q: no harness draws on account %q", name, name))
			continue
		}
		if c.Account[name].UsageCommand != nil && kind != quota.KindClaude {
			errs = append(errs, fmt.Errorf("account.%q.usage_command is for a claude account: account %q is of kind %q", name, name, kind))
		}
		if c.Account[name].TokenCommand != nil && kind != quota.KindClaude {
			errs = append(errs, fmt.Errorf("account.%q.token_command is for a claude account: account %q is of kind %q", name, name, kind))
		}
	}
	return errors.Join(errs...)
}

// wantKey is what a key of the projects table may be.
const wantKey = `want owner/repo, or <owner>/* for every repo of an owner`

// validateProject reports why p, the entry named key (an owner/repo or an <owner>/*), is not a
// project.
func (c Config) validateProject(key string, p Project) []error {
	var errs []error
	if p.Private != nil {
		if err := p.Private.Validate(); err != nil {
			errs = append(errs, fmt.Errorf("projects.%q.private: %w", key, err))
		}
	}
	if f := p.Filter; f != nil {
		if err := f.validate(); err != nil {
			errs = append(errs, fmt.Errorf("projects.%q.filter.%w", key, err))
		}
	}
	if d := p.Dispatch; d != nil {
		if err := d.validate(); err != nil {
			errs = append(errs, fmt.Errorf("projects.%q.dispatch: %w", key, err))
		}
	}
	if p.Triage && p.Dispatch == nil {
		errs = append(errs, fmt.Errorf("projects.%q.triage: needs a dispatch table, whose caps hold the triage agents", key))
	}
	if am := p.AutoMerge; am != nil {
		if err := am.validate(); err != nil {
			errs = append(errs, fmt.Errorf("projects.%q.auto_merge.%w", key, err))
		}
	}
	return errs
}

// Options are Load's inputs, all resolved by main.
type Options struct {
	Home        string // home directory `~` expands to; empty makes any `~` an error
	DefaultPath string // the user file's default path; a missing file there is not an error
	Config      string // --config: replaces DefaultPath, and must exist
}

// Defaults returns the built-in configuration.
func Defaults() Config {
	return Config{ProjectsRoot: projects.DefaultRoot, Quota: Quota{Grace: quota.DefaultGrace}}
}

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
		Backoff  *Backoff                    `toml:"backoff"`
		Dispatch **Limits                    `toml:"dispatch"`
		Linear   *map[string]LinearWorkspace `toml:"linear"`
		Jira     *map[string]JiraSite        `toml:"jira"`
		GitHub   *GitHub                     `toml:"github"`
		Quota    *Quota                      `toml:"quota"`
		Account  *map[string]Account         `toml:"account"`
		Pace     **Pace                      `toml:"pace"`
		Triage   *Triage                     `toml:"triage"`
	}{Filter: &cfg.Filter, Worklog: &cfg.Worklog, Backoff: &cfg.Backoff, Dispatch: &cfg.Dispatch, Linear: &cfg.Linear, Jira: &cfg.Jira, GitHub: &cfg.GitHub, Quota: &cfg.Quota, Account: &cfg.Account, Triage: &cfg.Triage, Pace: &cfg.Pace}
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
		if owner, ok := wildcardOwner(key); ok {
			if cfg.Wildcards == nil {
				cfg.Wildcards = map[string]Project{}
			}
			cfg.Wildcards[owner] = p
			continue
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

// wildcardOwner is the owner of key when key is an <owner>/* table's.
func wildcardOwner(key string) (string, bool) {
	owner, star, ok := strings.Cut(key, "/")
	return owner, ok && star == "*" && tracker.ValidRepo(owner+"/x")
}
