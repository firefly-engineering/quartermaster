package send

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/firefly-engineering/quartermaster/internal/rex"
	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
)

// openReview opens the review of IN_REVIEW record r (spec §9.1): a rex tab running `worklog
// review <id>`, in the worker's workspace when its pane is alive, else in the project's, and
// returns at once. It is the program of the tab that reads tuicr's comments and acts on them,
// so nothing here waits on the developer, and the record is not changed.
func (s Sender) openReview(ctx context.Context, date string, r *record.Record) (Sent, error) {
	if s.Exe == "" {
		return Sent{}, errors.New("review: cannot find this worklog executable to run in the tab")
	}
	c := s.client()
	var ws Workspace
	var cwd string
	if r.Pane != "" && !s.Config.Elsewhere(r.PaneMachine) {
		p, err := c.PaneGet(ctx, r.Pane)
		switch {
		case err == nil:
			ws, cwd = Workspace{ID: p.Workspace, Label: p.Workspace}, p.Cwd
			if spaces, err := c.WorkspaceList(ctx); err == nil {
				if i := slices.IndexFunc(spaces, func(w Workspace) bool { return w.ID == p.Workspace }); i >= 0 {
					ws.Label = spaces[i].Label
				}
			}
		case rex.Code(err) != rex.PaneNotFound:
			return Sent{}, err
		}
	}
	if ws.ID == "" {
		repo := DiscussionRepo(r)
		if repo == VaultRepo {
			return Sent{}, fmt.Errorf("%s has no project, and its worker is gone: set its repo to review it", r.ID)
		}
		var err error
		if ws, _, err = ProjectWorkspace(ctx, c, s.Config.Projects, repo); err != nil {
			return Sent{}, err
		}
		cwd = s.Config.Projects.Project(repo).Path
	}
	argv := append([]string{s.Exe}, s.Config.Flags.Command("review", "--date", date, r.ID)...)
	pane, err := c.TabRunIn(ctx, ws.ID, cwd, "review "+r.ID, argv)
	if err != nil {
		return Sent{}, fmt.Errorf("review %s: %w", r.ID, err)
	}
	return Sent{ID: r.ID, To: ws.Label, Pane: pane, Review: true}, nil
}
