package tools

import (
	"bytes"
	"context"
	"fmt"
	"path/filepath"
	"time"

	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/dashboard"
	"github.com/firefly-engineering/quartermaster/worklog/internal/engine"
)

// What dashboard did to a file.
const (
	DashboardWritten   = "written"
	DashboardUnchanged = "unchanged"
	DashboardKept      = "kept"
)

// DashboardInput is dashboard's input.
type DashboardInput struct {
	Force bool `json:"force,omitempty" jsonschema:"overwrite a file the developer edited, with the generated one"`
}

// DashboardFile is what dashboard did to one file.
type DashboardFile struct {
	Path   string `json:"path" jsonschema:"the file's path"`
	Result string `json:"result" jsonschema:"written (new, overwritten by force, or brought up to what this worklog generates), unchanged (already as generated) or kept (edited by the developer: use force to replace it)"`
}

// DashboardOutput is dashboard's result.
type DashboardOutput struct {
	Files     []DashboardFile `json:"files"`
	Warnings  []string        `json:"warnings,omitempty" jsonschema:"one line per file that is not as generated: the developer's edited parts, which are kept, and the parts the file lacks"`
	Committed bool            `json:"committed" jsonschema:"the files were committed as one jj change"`
	Skipped   string          `json:"skipped,omitempty" jsonschema:"why they were not committed"`
}

// dashboardFiles are the generated files that an upkeep judges, beside its manifest.
var dashboardFiles = []struct {
	rel string
	of  func(*dashboard.Files) *[]byte
}{
	{dashboard.BaseFile, func(f *dashboard.Files) *[]byte { return &f.Base }},
	{dashboard.PageFile, func(f *dashboard.Files) *[]byte { return &f.Page }},
	{dashboard.SnippetFile, func(f *dashboard.Files) *[]byte { return &f.Snippet }},
	{dashboard.ManifestFile, func(f *dashboard.Files) *[]byte { return &f.Manifest }},
}

// upkeep is the plan's writes that bring the dashboard's files up to this binary's (spec §4.6),
// and what became of each of dashboardFiles.
func (d Deps) upkeep(r engine.Reader, mode dashboard.Mode) (writes []engine.Write, results, warnings []string, err error) {
	var cur dashboard.Files
	for _, f := range dashboardFiles {
		b, existed, err := r.Read(f.rel)
		if err != nil {
			return nil, nil, nil, err
		}
		if existed {
			*f.of(&cur) = append([]byte{}, b...) // an empty file is not an absent one
		}
	}
	next, warnings, err := dashboard.Upkeep(cur, d.Config, mode)
	if err != nil {
		return nil, nil, nil, err
	}
	gen := dashboard.Generated(cur, d.Config)
	for _, f := range dashboardFiles {
		was, is := *f.of(&cur), *f.of(&next)
		switch {
		case !bytes.Equal(was, is) || (was == nil) != (is == nil):
			results = append(results, DashboardWritten)
			writes = append(writes, engine.Write{Rel: f.rel, Src: is})
		case dashboard.Same(f.rel, was, *f.of(&gen)):
			results = append(results, DashboardUnchanged)
		default:
			results = append(results, DashboardKept)
		}
	}
	return writes, results, warnings, nil
}

// dashboard writes Work items.base, Dashboard.md and Projects.md at the vault's root (ADR 0021),
// the folder beside the dated notes and `items/`, and the CSS snippet and the manifest under
// `.obsidian/`. The parts of a file that the developer edited are kept unless force; the others
// are regenerated (dashboard.Upkeep). A second run changes nothing. With Obsidian's surface off it is
// refused, forced or not: projects_active then makes and completes Projects.md, which is the store's.
func (d Deps) dashboard(ctx context.Context, in DashboardInput) (DashboardOutput, error) {
	if err := d.Config.CheckSurface(config.Obsidian); err != nil {
		return DashboardOutput{}, fmt.Errorf("dashboard: %w, so its files are not written; `worklog note active` keeps %s", err, dashboard.ProjectsFile)
	}
	vault, err := d.vault()
	if err != nil {
		return DashboardOutput{}, err
	}
	known := d.knownProjects(nil)
	mode := dashboard.Write
	if in.Force {
		mode = dashboard.Force
	}
	var out DashboardOutput
	res, err := d.engine().MutateFiles(ctx, d.today().Format(time.DateOnly), "dashboard",
		func(r engine.Reader) (engine.Plan, error) {
			writes, results, warnings, err := d.upkeep(r, mode)
			if err != nil {
				return engine.Plan{}, err
			}
			out = DashboardOutput{Warnings: warnings}
			for i, f := range dashboardFiles {
				if f.rel != dashboard.ManifestFile {
					out.Files = append(out.Files, DashboardFile{Path: filepath.Join(vault, f.rel), Result: results[i]})
				}
			}
			// Projects.md holds the developer's choices: a regeneration, forced or not, only adds
			// the projects it lacks, ticked.
			projects := DashboardFile{Path: filepath.Join(vault, dashboard.ProjectsFile), Result: DashboardUnchanged}
			if _, _, err := r.Read(dashboard.ProjectsFile); err != nil {
				return engine.Plan{}, err
			}
			// One that does not merge holds no properties: the developer's file, left as it is.
			if w, _, _, err := mergeProjects(r, known); err == nil && w != nil {
				projects.Result = DashboardWritten
				writes = append(writes, *w)
			}
			out.Files = append(out.Files, projects)
			return engine.Plan{Headline: "write the dashboard", Writes: writes}, nil
		})
	if err != nil {
		return DashboardOutput{}, fmt.Errorf("dashboard: %w", err)
	}
	out.Committed, out.Skipped = res.Committed, res.Skipped
	return out, nil
}

// keepDashboard brings the dashboard files that exist up to this binary's, as refresh does each
// time, and returns the warnings: what it kept of the developer's, and what is missing. With
// Obsidian's surface off it leaves them as they are.
func (d Deps) keepDashboard(ctx context.Context, date string) []string {
	if !d.Config.Shows(config.Obsidian) {
		return nil
	}
	var warnings []string
	if _, err := d.engine().MutateFiles(ctx, date, "refresh", func(r engine.Reader) (engine.Plan, error) {
		writes, _, w, err := d.upkeep(r, dashboard.Refresh)
		warnings = w
		return engine.Plan{Headline: "bring the dashboard up to date", Writes: writes}, err
	}); err != nil {
		return []string{"the dashboard was not brought up to date: " + err.Error()}
	}
	return warnings
}
