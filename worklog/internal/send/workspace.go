package send

import (
	"cmp"
	"context"
	"fmt"
	"os"
	"slices"
	"strings"

	"github.com/firefly-engineering/quartermaster/internal/rex"
	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
)

// ProjectWorkspace is the workspace of repo's project (spec §9.2). Its checkout comes from
// projects, by convention or override (spec §3); the workspace from rex's live state,
// the first of:
//
//  1. the workspace labelled as the project's override says;
//  2. the one workspace with a pane whose cwd is the checkout or under it;
//  3. the workspace labelled with the repo's name;
//  4. none of these: a workspace created at the checkout, labelled with the override, else
//     with the repo's name, without focus.
//
// root is the created workspace's initial shell pane, "" when one was found. A missing
// checkout is an error, and nothing is cloned. Send and workspace_open resolve here; the tool
// never closes a workspace it created.
func ProjectWorkspace(ctx context.Context, c rex.Client, projects config.Projects, repo string) (ws Workspace, root string, err error) {
	return projectWorkspace(ctx, c, projects, repo, false)
}

// ProjectWorkspaceForTab is ProjectWorkspace for a caller that opens its own tab (a fresh run or
// a review tab): an existing workspace is returned untouched, and when none exists yet it creates
// one with no initial tab (WorkspaceCreateEmpty) so that the caller's tab becomes its first and
// only tab, with no bare shell beside it.
func ProjectWorkspaceForTab(ctx context.Context, c rex.Client, projects config.Projects, repo string) (Workspace, error) {
	ws, _, err := projectWorkspace(ctx, c, projects, repo, true)
	return ws, err
}

func projectWorkspace(ctx context.Context, c rex.Client, projects config.Projects, repo string, empty bool) (ws Workspace, root string, err error) {
	p := projects.Project(repo)
	spaces, err := c.WorkspaceList(ctx)
	if err != nil {
		return Workspace{}, "", err
	}
	if p.Workspace != "" {
		switch ws, n := labelled(spaces, p.Workspace); n {
		case 0:
			return create(ctx, c, repo, p.Path, p.Workspace, empty)
		case 1:
			return ws, "", nil
		default:
			return Workspace{}, "", fmt.Errorf("projects.%q.workspace: %d workspaces labelled %q", repo, n, p.Workspace)
		}
	}

	if p.Path != "" {
		panes, err := c.PaneList(ctx)
		if err != nil {
			return Workspace{}, "", err
		}
		var at []Workspace
		for _, pn := range panes {
			if !InCheckout(p.Path, pn.Cwd) || slices.ContainsFunc(at, func(w Workspace) bool { return w.ID == pn.Workspace }) {
				continue
			}
			ws := Workspace{ID: pn.Workspace, Label: pn.Workspace}
			if i := slices.IndexFunc(spaces, func(w Workspace) bool { return w.ID == pn.Workspace }); i >= 0 {
				ws.Label = spaces[i].Label
			}
			at = append(at, ws)
		}
		switch len(at) {
		case 0:
		case 1:
			return at[0], "", nil
		default:
			names := make([]string, len(at))
			for i, w := range at {
				names[i] = fmt.Sprintf("%q (%s)", w.Label, w.ID)
			}
			return Workspace{}, "", fmt.Errorf("workspaces %s each have a pane in %s: set projects.%q.workspace to the project's",
				strings.Join(names, ", "), p.Path, repo)
		}
	}

	_, name, _ := strings.Cut(repo, "/")
	switch ws, n := labelled(spaces, name); n {
	case 0:
		return create(ctx, c, repo, p.Path, name, empty)
	case 1:
		return ws, "", nil
	default:
		return Workspace{}, "", fmt.Errorf("%d workspaces labelled %q: set projects.%q.workspace to the project's", n, name, repo)
	}
}

// WorkspaceElsewhere is ProjectWorkspaceForTab on another machine, whose rex server c calls: the
// workspace labelled as the project's override says, else with the repo's name, created empty
// (with no initial tab) when there is none so the run's tab becomes its first. The project may
// have no checkout there, so none is looked for.
func WorkspaceElsewhere(ctx context.Context, c rex.Client, projects config.Projects, repo string) (Workspace, error) {
	_, name, _ := strings.Cut(repo, "/")
	label := cmp.Or(projects.Project(repo).Workspace, name)
	spaces, err := c.WorkspaceList(ctx)
	if err != nil {
		return Workspace{}, err
	}
	switch ws, n := labelled(spaces, label); n {
	case 0:
		return c.WorkspaceCreateEmpty(ctx, label)
	case 1:
		return ws, nil
	default:
		return Workspace{}, fmt.Errorf("%d workspaces there are labelled %q: rename all but one", n, label)
	}
}

// labelled is the one workspace of spaces labelled label, and how many distinct workspaces
// are: the workspace is zero unless that is 1.
func labelled(spaces []Workspace, label string) (Workspace, int) {
	var ids []string
	for _, w := range spaces {
		if w.Label == label && !slices.Contains(ids, w.ID) {
			ids = append(ids, w.ID)
		}
	}
	if len(ids) != 1 {
		return Workspace{}, len(ids)
	}
	return Workspace{ID: ids[0], Label: label}, 1
}

// create is §9.2's step 4: a workspace for repo, labelled label, at its checkout, which
// must exist. When empty is true, the workspace is created with no initial tab.
func create(ctx context.Context, c rex.Client, repo, checkout, label string, empty bool) (Workspace, string, error) {
	if checkout == "" {
		return Workspace{}, "", fmt.Errorf("no workspace for %s, and no checkout to open one at: set projects.root, or projects.%q.path", repo, repo)
	}
	if fi, err := os.Stat(checkout); err != nil || !fi.IsDir() {
		return Workspace{}, "", fmt.Errorf("no workspace for %s, and no checkout of it at %s to open one at; nothing is cloned: clone it there, or set projects.%q.path",
			repo, checkout, repo)
	}
	if empty {
		ws, err := c.WorkspaceCreateEmpty(ctx, label)
		return ws, "", err
	}
	root, err := c.WorkspaceCreate(ctx, checkout, label)
	if err != nil {
		return Workspace{}, "", err
	}
	return Workspace{ID: root.Workspace, Label: label}, root.ID, nil
}
