package run

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"

	"github.com/firefly-engineering/quartermaster/worklog/internal/dispatch"
	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
)

// RemoveCheckout removes ws, `<workspace_root>/<owner>/<repo>/<name>`, a finished fresh
// dispatch's checkout, rec's ws or its spare_ws, from the project of owner/repo, as dispatch made it
// there (ADR 0004): with jj when the project has .jj, else with git. A sandboxed run's clone, told by
// the checkout itself (dispatch.IsClone), has its commits fetched into the project first, and those
// only the run keeps abandoned (ADR 0025). It returns "" once ws is removed, or found gone, else why
// it stays, to be retried by the next refresh. The caller has closed the tab of the agent that worked
// there. It holds the run lock meanwhile (spec §7), which the caller must not: another caller may be
// publishing from ws, or in its project. rec is the record as the caller judged it: read again under
// the lock, it must still be that one and hold ws, or ws stays, as a run may be at work there again.
func (d Deps) RemoveCheckout(ctx context.Context, rec *record.Record, ws string) (reason string) {
	owner, name, _ := dispatch.SplitCheckout(ws)
	repo := owner + "/" + name
	project := d.Projects.Project(repo).Path
	if project == "" {
		return fmt.Sprintf("removing checkout %s: neither projects.root nor projects.%q.path is set; retried next refresh", ws, repo)
	}
	unlock, err := d.lockRun(ctx)
	if err != nil {
		return fmt.Sprintf("removing checkout %s: %v; retried next refresh", ws, err)
	}
	defer unlock()
	now, err := d.Store.Get(rec.ID)
	if err != nil {
		return fmt.Sprintf("removing checkout %s: its record could not be read again: %v; retried next refresh", ws, err)
	}
	why := changed(rec, now)
	if why == "" && ws != now.WS && ws != now.SpareWS {
		why = "it no longer records that checkout"
	}
	if why != "" {
		return fmt.Sprintf("removing checkout %s: %s since refresh read it; retried next refresh", ws, why)
	}
	switch {
	case dispatch.IsClone(ws):
		err = d.cloneRemove(ctx, project, ws)
	case dispatch.IsJJ(project):
		err = d.jjRemove(ctx, project, ws)
	default:
		err = d.gitRemove(ctx, project, ws)
	}
	if err != nil {
		return fmt.Sprintf("removing checkout %s: %v; retried next refresh", ws, err)
	}
	return ""
}

// jjRemove snapshots ws, stale or not, so its last edits are in a commit, forgets it in
// project, and deletes it. The workspace's name is ws's, as dispatch names it. Forgetting
// a workspace already forgotten is not an error, so a deletion that failed is retried whole.
func (d Deps) jjRemove(ctx context.Context, project, ws string) error {
	there, err := exists(ws)
	if err != nil {
		return err
	}
	if there {
		// A workspace whose commit was rewritten elsewhere, as linearising a stack does, is
		// stale: update-stale first snapshots its edits into a commit of their own. On one not
		// stale it does nothing.
		if _, err := d.JJ(ctx, "-R", ws, "workspace", "update-stale"); err != nil {
			return err
		}
		if _, err := d.JJ(ctx, "-R", ws, "status"); err != nil {
			return err
		}
	}
	// The forget needs no snapshot of the project's own working copy.
	_, _, name := dispatch.SplitCheckout(ws)
	if _, err := d.JJ(ctx, "-R", project, "--ignore-working-copy", "workspace", "forget", name); err != nil {
		return err
	}
	return os.RemoveAll(ws)
}

// gitRemove removes the worktree ws of project, never forced: git refuses a dirty one. A
// worktree whose directory is gone is pruned.
func (d Deps) gitRemove(ctx context.Context, project, ws string) error {
	there, err := exists(ws)
	if err != nil {
		return err
	}
	if !there {
		_, err = d.Git(ctx, "-C", project, "worktree", "prune")
		return err
	}
	_, err = d.Git(ctx, "-C", project, "worktree", "remove", ws)
	return err
}

// exists reports whether anything is at path.
func exists(path string) (bool, error) {
	_, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}
