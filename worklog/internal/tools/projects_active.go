package tools

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/firefly-engineering/quartermaster/worklog/internal/dashboard"
	"github.com/firefly-engineering/quartermaster/worklog/internal/engine"
)

// ProjectsActiveInput is projects_active's input.
type ProjectsActiveInput struct {
	Known []string `json:"known,omitempty" jsonschema:"projects (owner/repo) the caller knows of, such as bosun's expanded projects; each Projects.md lacks is added ticked"`
}

// ProjectsActiveOutput is projects_active's result.
type ProjectsActiveOutput struct {
	Inactive  []string `json:"inactive" jsonschema:"the projects Projects.md switches off, sorted; empty when none"`
	Added     []string `json:"added" jsonschema:"the projects this call added to Projects.md, ticked; empty when none"`
	Committed bool     `json:"committed" jsonschema:"Projects.md was committed as one jj change"`
	Skipped   string   `json:"skipped,omitempty" jsonschema:"why it was not committed"`
}

// knownProjects is every project Projects.md should hold: the config's, the caller's extra and
// every repo a record names, sorted.
func (d Deps) knownProjects(extra []string) []string {
	set := map[string]bool{}
	for r := range maps.Keys(d.Config.Projects.Repos) {
		set[r] = true
	}
	for _, r := range extra {
		set[r] = true
	}
	// A record that does not parse is skipped, as the views skip it: it names no project.
	recs, _ := d.records().List(nil)
	for _, r := range recs {
		set[r.Repo] = true
	}
	delete(set, "")
	return slices.Sorted(maps.Keys(set))
}

// mergeProjects is the plan's write of Projects.md: cur with the projects it lacks, or nothing
// when it has them all. It adds, and never flips a value (spec §4.6).
func mergeProjects(r engine.Reader, known []string) (w *engine.Write, cur []byte, added []string, err error) {
	cur, existed, err := r.Read(dashboard.ProjectsFile)
	if err != nil {
		return nil, nil, nil, err
	}
	src, added, err := dashboard.MergeProjects(cur, known)
	if err != nil {
		return nil, nil, nil, err
	}
	if existed && len(added) == 0 {
		return nil, cur, nil, nil
	}
	return &engine.Write{Rel: dashboard.ProjectsFile, Src: src}, src, added, nil
}

// projectsActive reads which projects the developer switched off in Projects.md, and adds the
// projects it lacks, ticked: the config's, the caller's and the records'. It is bosun's only
// way to Projects.md (the CLI is its client, docs/bosun.md): it writes nothing when nothing
// is missing.
func (d Deps) projectsActive(ctx context.Context, in ProjectsActiveInput) (ProjectsActiveOutput, error) {
	if _, err := d.vault(); err != nil {
		return ProjectsActiveOutput{}, err
	}
	known := d.knownProjects(in.Known)
	out := ProjectsActiveOutput{Inactive: []string{}, Added: []string{}}
	res, err := d.engine().MutateFiles(ctx, d.today().Format(time.DateOnly), "projects_active",
		func(r engine.Reader) (engine.Plan, error) {
			w, cur, added, err := mergeProjects(r, known)
			if err != nil {
				return engine.Plan{}, err
			}
			if out.Inactive, err = dashboard.InactiveProjects(cur); err != nil {
				return engine.Plan{}, err
			}
			out.Added = added
			plan := engine.Plan{Headline: "add projects to Projects.md"}
			if w != nil {
				plan.Writes = append(plan.Writes, *w)
			}
			return plan, nil
		})
	if err != nil {
		return ProjectsActiveOutput{}, fmt.Errorf("projects_active: %w", err)
	}
	out.Committed, out.Skipped = res.Committed, res.Skipped
	if out.Inactive == nil {
		out.Inactive = []string{}
	}
	if out.Added == nil {
		out.Added = []string{}
	}
	return out, nil
}
