package config

import (
	"errors"
	"fmt"
	"strings"

	"github.com/BurntSushi/toml"

	"github.com/firefly-engineering/quartermaster/internal/tracker"
)

// Filter narrows the issues bosun picks as new work. The top-level [filter] is every project's;
// a project's own filter replaces it whole, its fields never merged with the top-level's.
type Filter struct {
	// Assignee passes an issue assigned to any of these tracker logins; "me" is the key's own
	// user. Empty: no assignee filter.
	Assignee []string `toml:"assignee"`
	// GitHub is a query in GitHub's issue search syntax, for the GitHub projects only; it can
	// only narrow. Empty: none.
	GitHub string `toml:"github"`
	// Linear is a Linear IssueFilter as a TOML table, for the Linear projects only; it can only
	// narrow. Empty: none.
	// It decodes as any, so a value that is not a table is reported by validate, not dropped.
	Linear any `toml:"linear"`
	// Jira is a fragment of JQL, for the Jira projects only; it can only narrow. Empty: none.
	Jira string `toml:"jira"`
	// Beadwork is a list of `bw list` flags and their values, for the projects with a private
	// tracker only: `["--label", "backend", "--priority", "1"]`. Only --type, --label, --priority
	// and --grep are accepted. It can only narrow. Empty: none.
	Beadwork []string `toml:"beadwork"`
}

func (f Filter) validate() error {
	for _, login := range f.Assignee {
		if strings.TrimSpace(login) == "" {
			return errors.New("assignee: an empty login")
		}
	}
	if f.GitHub != "" && strings.TrimSpace(f.GitHub) == "" {
		return errors.New("github: a blank query")
	}
	if _, ok := f.Linear.(map[string]any); f.Linear != nil && !ok {
		return fmt.Errorf("linear: want a table, got %T", f.Linear)
	}
	if f.Jira != "" && strings.TrimSpace(f.Jira) == "" {
		return errors.New("jira: a blank query")
	}
	if err := tracker.CheckBeadworkFilter(f.Beadwork); err != nil {
		return fmt.Errorf("beadwork: %w", err)
	}
	return nil
}

// nativeLinear reports whether key is inside a filter's linear table, whose keys are Linear's
// own: the decoder reports them undecoded, since a generic map has no fields to match.
func nativeLinear(key toml.Key) bool {
	for i := 0; i+2 < len(key); i++ {
		if key[i] == "filter" && key[i+1] == "linear" {
			return true
		}
	}
	return false
}

// ProjectFilter is the filter repo's new work is picked by: its own when it has one, else the
// top-level one, else none.
func (c Config) ProjectFilter(repo string) tracker.Filter {
	f := c.Filter
	if p, ok := c.Projects[repo]; ok && p.Filter != nil {
		f = p.Filter
	}
	if f == nil {
		return tracker.Filter{}
	}
	linear, _ := f.Linear.(map[string]any)
	return tracker.Filter{Assignees: f.Assignee, GitHub: f.GitHub, Linear: linear, Jira: f.Jira, Beadwork: f.Beadwork}
}
