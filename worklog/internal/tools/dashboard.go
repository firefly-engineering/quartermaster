package tools

import (
	"bytes"
	"context"
	"fmt"
	"time"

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
	Result string `json:"result" jsonschema:"written (new, overwritten by force, or given a view it lacked), unchanged (already as generated) or kept (edited by the developer: use force to replace it)"`
}

// DashboardOutput is dashboard's result.
type DashboardOutput struct {
	Files     []DashboardFile `json:"files"`
	Committed bool            `json:"committed" jsonschema:"the files were committed as one jj change"`
	Skipped   string          `json:"skipped,omitempty" jsonschema:"why they were not committed"`
}

// dashboard writes Work items.base, Dashboard.md and Projects.md at the vault's root (ADR 0021), the folder
// beside the dated notes and `items/`, and the CSS snippet under `.obsidian/snippets/`. A file that exists and differs from what is generated
// is the developer's, who owns the layout once it is written: it is kept unless force, except
// that a view added since the page and the base were written is inserted into them. A file
// already as generated is left alone, so a second run changes nothing.
func (d Deps) dashboard(ctx context.Context, in DashboardInput) (DashboardOutput, error) {
	if _, err := d.vault(); err != nil {
		return DashboardOutput{}, err
	}
	known := d.knownProjects(nil)
	gen := []struct {
		rel string
		src func(cur []byte) []byte
		// merge marks a file the developer edits by design: it is never kept nor replaced, only
		// completed. src is then the file with what it lacks added.
		merge bool
		// add, without force, completes an edited file by insertion alone; nil, or nothing to
		// add, keeps it.
		add func(cur []byte) []byte
	}{
		{dashboard.BaseFile, func([]byte) []byte { return dashboard.Base(d.Config) }, false,
			func(cur []byte) []byte { return dashboard.AddToBase(cur, d.Config) }},
		// The page keeps the pulse block bosun wrote, so a regeneration is not a change.
		{dashboard.PageFile, dashboard.PageKeeping, false, nil},
		{dashboard.SnippetFile, func([]byte) []byte { return dashboard.Snippet() }, false, nil},
		// Projects.md holds the developer's choices: a regeneration, forced or not, only adds
		// the projects it lacks, ticked.
		{dashboard.ProjectsFile, func(cur []byte) []byte {
			src, _, err := dashboard.MergeProjects(cur, known)
			if err != nil {
				return cur // not properties: the developer's file, kept
			}
			return src
		}, true, nil},
	}
	results := make([]string, len(gen))
	waitingView := false // the base, written first, has the view the page would embed
	res, err := d.engine().MutateFiles(ctx, d.today().Format(time.DateOnly), "dashboard",
		func(r engine.Reader) (engine.Plan, error) {
			plan := engine.Plan{Headline: "write the dashboard"}
			for i, g := range gen {
				cur, existed, err := r.Read(g.rel)
				if err != nil {
					return engine.Plan{}, err
				}
				src := g.src(cur)
				kept := existed && !in.Force && !g.merge && !bytes.Equal(cur, src)
				add := g.add
				if g.rel == dashboard.PageFile && waitingView {
					add = dashboard.AddToPage
				}
				if kept && add != nil {
					if added := add(cur); !bytes.Equal(added, cur) {
						src, kept = added, false
					}
				}
				if g.rel == dashboard.BaseFile {
					final := src
					if kept {
						final = cur
					}
					waitingView = dashboard.HasWaitingView(final)
				}
				switch {
				case existed && bytes.Equal(cur, src):
					results[i] = DashboardUnchanged
				case kept:
					results[i] = DashboardKept
				default:
					results[i] = DashboardWritten
					plan.Writes = append(plan.Writes, engine.Write{Rel: g.rel, Src: src})
				}
			}
			return plan, nil
		})
	if err != nil {
		return DashboardOutput{}, fmt.Errorf("dashboard: %w", err)
	}
	out := DashboardOutput{Committed: res.Committed, Skipped: res.Skipped}
	vault, _ := d.vault()
	for i, g := range gen {
		out.Files = append(out.Files, DashboardFile{Path: vault + "/" + g.rel, Result: results[i]})
	}
	return out, nil
}
