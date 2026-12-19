package tools

import (
	"context"
	"maps"
	"slices"
)

// ProjectsReadInput is projects_read's input: none.
type ProjectsReadInput struct{}

// ProjectLinear is the Linear team a project's issues live in.
type ProjectLinear struct {
	Team    string  `json:"team" jsonschema:"<workspace>/<TEAM>, such as acme/ENG"`
	Project *string `json:"project,omitempty" jsonschema:"the Linear project's name that narrows the team; absent: every project of the team"`
}

// ProjectConfig is one configured project.
type ProjectConfig struct {
	Repo   string         `json:"repo" jsonschema:"owner/repo"`
	Linear *ProjectLinear `json:"linear,omitempty" jsonschema:"the project's Linear mapping, absent when its issues are its repo's"`
}

// ProjectsReadOutput is projects_read's result.
type ProjectsReadOutput struct {
	Projects []ProjectConfig `json:"projects" jsonschema:"every project with an entry in the config, sorted by repo; empty when none"`
}

// projectsRead returns the projects the config declares, with their Linear mapping, which
// bosun takes from here instead of declaring its own. It reads no note and writes nothing.
func (d Deps) projectsRead(_ context.Context, _ ProjectsReadInput) (ProjectsReadOutput, error) {
	out := ProjectsReadOutput{Projects: []ProjectConfig{}}
	for _, repo := range slices.Sorted(maps.Keys(d.Config.Projects.Repos)) {
		v := ProjectConfig{Repo: repo}
		if l := d.Config.Projects.Repos[repo].Linear; l != nil {
			v.Linear = &ProjectLinear{Team: l.Team, Project: l.Project}
		}
		out.Projects = append(out.Projects, v)
	}
	return out, nil
}
