package tools

import (
	"cmp"
	"context"
	"maps"
	"slices"
	"strings"

	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/dispatch"
)

// ProjectsReadInput is projects_read's input: none.
type ProjectsReadInput struct{}

// ProjectLinear is the Linear team a project's issues live in.
type ProjectLinear struct {
	Team    string  `json:"team" jsonschema:"<workspace>/<TEAM>, such as acme/ENG"`
	Project *string `json:"project,omitempty" jsonschema:"the Linear project's name that narrows the team; absent: every project of the team"`
}

// ProjectJira is the Jira project a project's tickets live in.
type ProjectJira struct {
	Project string `json:"project" jsonschema:"<site>/<KEY>, such as acme/ENG"`
	// TrustedAuthors is the site's, declared there alone: bosun judges by it too.
	TrustedAuthors []string `json:"trusted_authors,omitempty" jsonschema:"[jira.<site>] trusted_authors, each jira:<accountId>: the accounts whose words are the developer's besides the site's own account"`
}

// ProjectConfig is one configured project or `<owner>/*` owner table.
type ProjectConfig struct {
	Repo     string         `json:"repo" jsonschema:"owner/repo, or <owner>/* for an owner table"`
	Linear   *ProjectLinear `json:"linear,omitempty" jsonschema:"the project's Linear mapping, absent when its issues are its repo's"`
	Jira     *ProjectJira   `json:"jira,omitempty" jsonschema:"the project's Jira project (ADR 0034), absent when its issues are not Jira's"`
	Accounts []string       `json:"accounts" jsonschema:"the accounts a fresh dispatch of the project may use (ADR 0024), sorted: its perimeter, less, when its runs may be isolated by playpen, those playpen cannot run on"`
	// Environment is where the project's runs work (dispatch.RunEnvironment).
	Environment string `json:"environment,omitempty" jsonschema:"the environment its runs work in, by its name in the config (ADR 0032), or +sandbox, the default playpen, or +none, the host, when its isolation gives one of those; when its machines would not all give the same, the one the project names, or, of several, the one a run on this machine would get. Absent for none: each harness's sandbox key then decides"`
	// EnvironmentPerRun keeps bosun from holding a run for the failure of an environment it would not use.
	EnvironmentPerRun bool `json:"environment_per_run,omitempty" jsonschema:"whether a machine is configured for its runs and they may be claimed in different environments, by the machine, the issue's labels and the tier: environment then speaks for no one run, and a harness failing its preflight there holds none, as the dispatch checks the one it chooses and waits"`
	// Elsewhere keeps bosun from holding on this machine what another can take (ADR 0033).
	Elsewhere bool `json:"elsewhere,omitempty" jsonschema:"whether its machines include another than this one: a dispatch then checks each machine and passes over one that fails, so a harness failing its preflight here holds none of its work"`
	// Identity is what bosun reads and merges the project under (config.IdentityOf).
	Identity *ProjectIdentity `json:"identity,omitempty" jsonschema:"the GitHub identity its work is done under; absent: the developer's default"`
}

// ProjectIdentity is the GitHub identity a project's work is done under.
type ProjectIdentity struct {
	Name        string `json:"name" jsonschema:"its name in the config"`
	GHConfigDir string `json:"gh_config_dir" jsonschema:"the gh configuration directory that holds its login, for GH_CONFIG_DIR"`
}

// ProjectsReadOutput is projects_read's result.
type ProjectsReadOutput struct {
	DefaultAccounts []string `json:"default_accounts" jsonschema:"the accounts a fresh dispatch of a project not listed may use, sorted: every configured account that is not reserved, less, with a default_environment that has a boundary, those that cannot run in it"`
	// DefaultEnvironment is dispatch.RunEnvironment for a project that is not listed.
	DefaultEnvironment string `json:"default_environment,omitempty" jsonschema:"the environment the runs of a project not listed work in, [projects] environment (ADR 0032), of several as environment is. Absent for none: each harness's sandbox key then decides"`
	// DefaultEnvironmentPerRun is EnvironmentPerRun for a project that is not listed.
	DefaultEnvironmentPerRun bool              `json:"default_environment_per_run,omitempty" jsonschema:"environment_per_run for a project not listed"`
	AccountKinds             map[string]string `json:"account_kinds,omitempty" jsonschema:"each configured account name to the harness kind that draws on it"`
	Projects                 []ProjectConfig   `json:"projects" jsonschema:"every project and <owner>/* table with an entry in the config, sorted by repo; empty when none"`
	NeedsLabelPrefix         string            `json:"needs_label_prefix,omitempty" jsonschema:"[dispatch] needs_label_prefix: an issue's label that starts with it adds the capability after it to its project's needs (ADR 0033); absent: no label does"`
	FollowupLabel            string            `json:"followup_label,omitempty" jsonschema:"[publish] followup_label, the label of the issues filed from a sandboxed worker's follow-ups; absent: from-agent"`
}

// projectsRead returns the projects and `<owner>/*` tables the config declares, with their
// effective Linear or Jira mapping and accounts, and the default accounts and environment for any project
// not listed. bosun takes each project's Linear team or Jira project and perimeter from here instead of
// declaring its own. It reads no note and writes nothing.
func (d Deps) projectsRead(_ context.Context, _ ProjectsReadInput) (ProjectsReadOutput, error) {
	out := ProjectsReadOutput{
		DefaultAccounts:  nonNil(d.Config.DefaultAccounts()),
		AccountKinds:     d.Config.AccountKinds(),
		Projects:         []ProjectConfig{},
		FollowupLabel:    d.Config.Publish.FollowupLabel,
		NeedsLabelPrefix: d.Config.Dispatch.NeedsLabelPrefix,
	}
	perRun := func(repo string) bool { return dispatch.EnvironmentPerRun(d.Config, d.Environment, repo) }
	environment := func(repo string) string { return dispatch.RunEnvironment(d.Config, d.Environment, repo) }
	if d.Config.Projects.Environment != nil {
		out.DefaultEnvironment = environment(config.AnyRepo)
		out.DefaultEnvironmentPerRun = perRun(config.AnyRepo)
		out.DefaultAccounts = nonNil(dispatch.RunAccounts(d.Config, d.Environment, config.AnyRepo))
	}
	elsewhere := func(repo string) bool { return slices.ContainsFunc(d.Config.Pool(repo), d.Config.Elsewhere) }
	identity := func(repo string) *ProjectIdentity {
		who := d.Config.IdentityOf(repo)
		if who.Default() {
			return nil
		}
		return &ProjectIdentity{Name: who.Name, GHConfigDir: who.GHConfigDir}
	}
	for _, owner := range slices.Sorted(maps.Keys(d.Config.Projects.Wildcards)) {
		w := d.Config.Projects.Wildcards[owner]
		v := ProjectConfig{Repo: owner + "/*", Accounts: nonNil(dispatch.RunAccounts(d.Config, d.Environment, owner+"/*")), Environment: environment(owner + "/*"), EnvironmentPerRun: perRun(owner + "/*"), Elsewhere: elsewhere(owner + "/*"), Identity: identity(owner + "/*")}
		if l := w.Linear; l != nil {
			v.Linear = &ProjectLinear{Team: l.Team, Project: l.Project}
		}
		out.Projects = append(out.Projects, v)
	}
	for _, repo := range slices.Sorted(maps.Keys(d.Config.Projects.Repos)) {
		pr := d.Config.Projects.Project(repo)
		v := ProjectConfig{Repo: repo, Accounts: nonNil(dispatch.RunAccounts(d.Config, d.Environment, repo)), Environment: environment(repo), EnvironmentPerRun: perRun(repo), Elsewhere: elsewhere(repo), Identity: identity(repo)}
		if l := pr.Linear; l != nil {
			v.Linear = &ProjectLinear{Team: l.Team, Project: l.Project}
		}
		if j := pr.Jira; j != nil {
			site, _, _ := strings.Cut(j.Project, "/")
			v.Jira = &ProjectJira{Project: j.Project, TrustedAuthors: d.Config.Jira[site].TrustedAuthors}
		}
		out.Projects = append(out.Projects, v)
	}
	slices.SortFunc(out.Projects, func(a, b ProjectConfig) int {
		return cmp.Compare(a.Repo, b.Repo)
	})
	return out, nil
}

func nonNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}
