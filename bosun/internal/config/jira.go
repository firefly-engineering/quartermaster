package config

import (
	"errors"
	"fmt"
	"maps"
	"slices"

	"github.com/firefly-engineering/quartermaster/internal/tracker"
)

// JiraSource says which Jira tickets belong to a project: those of one Jira project, whole (ADR 0034).
type JiraSource struct {
	Project string // <site>/<KEY>, such as acme/ENG
	// TrustedAuthors are the accounts, each `jira:<accountId>`, that are the developer's own, or their
	// agents', besides the site's own account, as Triage.TrustedAuthors are on GitHub.
	TrustedAuthors []string
}

// JiraSite is one Jira Cloud site bosun reaches, as the worklog's [jira.<site>] does: the account's
// email and the command that prints its API token, as an argv (ADR 0034). bosun runs it at most once,
// when a Jira call first needs the token; the token is never written in config.
type JiraSite struct {
	Email           string   `toml:"email"`
	APITokenCommand []string `toml:"api_token_command"`
}

// validate reports why s is not a site.
func (s JiraSite) validate() error {
	if s.Email == "" {
		return errors.New("email is not set: name the account that the API token belongs to")
	}
	if len(s.APITokenCommand) == 0 || s.APITokenCommand[0] == "" {
		return errors.New("api_token_command is not set: name the command that prints the account's API token")
	}
	return nil
}

// movedJira refuses a project's `jira` key in bosun.toml, as movedLinear does its `linear` one: the
// worklog's config alone declares it.
type movedJira struct{}

// UnmarshalTOML implements toml.Unmarshaler.
func (movedJira) UnmarshalTOML(any) error {
	return errors.New("jira: declare it in worklog.toml, as projects.\"<owner>/<repo>\".jira = { project }; bosun reads it from the worklog")
}

// ResolveJira sets each project's Jira source from byRepo, the worklog's mapping by owner/repo, and
// checks it: a well-formed Jira project, and for a project that has a dispatch or an auto_merge table a
// [jira.<site>] to reach the site with. A repo of byRepo that is no project here is left out; a
// project with no entry has none. Every problem is reported, joined.
func (c *Config) ResolveJira(byRepo map[string]JiraSource) error {
	var errs []error
	for _, repo := range slices.Sorted(maps.Keys(c.Projects)) {
		pr := c.Projects[repo]
		pr.Jira = nil
		if j, ok := byRepo[repo]; ok {
			site, _, err := tracker.ParseJiraProject(j.Project)
			if err != nil {
				errs = append(errs, fmt.Errorf("worklog projects.%q.jira: %w", repo, err))
				continue
			}
			pr.Jira = &j
			if _, ok := c.Jira[site]; !ok {
				for _, use := range []struct {
					on   bool
					name string
				}{{pr.Dispatch != nil, "dispatch"}, {pr.AutoMerge != nil, "auto_merge"}} {
					if use.on {
						errs = append(errs, fmt.Errorf("projects.%q.%s: its Jira project %q (from the worklog) needs a [jira.%s] with email and api_token_command", repo, use.name, j.Project, site))
					}
				}
			}
		}
		c.Projects[repo] = pr
	}
	return errors.Join(errs...)
}
