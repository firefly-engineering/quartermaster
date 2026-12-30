package run

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/firefly-engineering/quartermaster/worklog/internal/checkout"
	"github.com/firefly-engineering/quartermaster/worklog/internal/dispatch"
	"github.com/firefly-engineering/quartermaster/worklog/internal/environment"
	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
)

// RemoveCheckout removes ws, `<workspace_root>/<owner>/<repo>/<name>`, a finished fresh
// dispatch's checkout, rec's ws or its spare_ws, from the project of owner/repo, as dispatch made it
// there (ADR 0004): with jj when the project has .jj, else with git. A sandboxed run's clone, told by
// its store (environment.Own), has its commits fetched into the project first, and those
// only the run keeps abandoned (ADR 0025). It returns "" once ws is removed, or found gone, else why
// it stays, to be retried by the next refresh. The caller has closed the tab of the agent that worked
// there. It holds the run lock meanwhile (spec §7), which the caller must not: another caller may be
// publishing from ws, or in its project. rec is the record as the caller judged it: read again under
// the lock, it must still be that one and hold ws, or ws stays, as a run may be at work there again.
func (all Deps) RemoveCheckout(ctx context.Context, rec *record.Record, ws string) (reason string) {
	run := dispatch.PlacedOf(rec, ws)
	repo := run.Repo
	d := all.as(repo)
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
		return fmt.Sprintf("removing checkout %s: %s since it was read; retried next refresh", ws, why)
	}
	store, err := d.collect(run).Store(ctx)
	there := store != environment.Gone
	switch {
	case err != nil:
	case !there && d.away(rec, ws): // the project here never knew it: only its environment may keep something of it
		err = d.removeAway(run)
	case store == environment.Own:
		err = d.cloneRemove(ctx, project, run, d.away(rec, ws))
	case !there && checkout.IsClone(ws):
		// Its guest is gone, and its work with it: what is left is the clone that the guest's was made from.
		repoDir := project
		if !dispatch.IsJJ(project) {
			repoDir = d.publisherJJ(repo)
		}
		err = d.dropRun(ctx, project, repoDir, run, false)
	case dispatch.IsJJ(project):
		err = d.jjRemove(ctx, project, ws, there)
	default:
		err = d.gitRemove(ctx, project, ws, there)
	}
	if err != nil {
		return fmt.Sprintf("removing checkout %s: %v; retried next refresh", ws, err)
	}
	return ""
}

// Rest has the environment of rec's run, published or WAITING, give back what it holds of the host while no agent
// works in it: a guest is stopped until a later agent, or a collection, starts it again. It returns why it
// could not, "" when it did or need not. rec is the record as the caller judged it: one that changed since
// may have an agent again, and is left to the next refresh. A dispatch that is only starting one has
// written nothing on the record yet: the environment looks for it (environment.Environment.Rest).
//
// read is Result.Read of a Settle that began with the agent's tab gone already. A run whose report is
// read again by each refresh does not rest without it: its report may be one that nobody has taken in.
func (d Deps) Rest(ctx context.Context, rec *record.Record, read environment.Reading) (reason string) {
	if d.has(rec) && read != environment.AllRead {
		return ""
	}
	run := dispatch.PlacedOf(rec, rec.WS)
	if d.Store == nil || !environment.Named(run.Claimed) || d.Environment.Missing(run) != nil {
		return ""
	}
	if now, err := d.Store.Get(rec.ID); err != nil || changed(rec, now) != "" {
		return ""
	}
	if err := d.Environment.Rest(ctx, run, read); err != nil {
		return fmt.Sprintf("%s: environment %q still holds memory for its run, which has no agent's tab: %v; retried next refresh", rec.ID, run.Claimed, err)
	}
	return ""
}

// away reports whether ws, a checkout of rec, is on another machine.
func (d Deps) away(rec *record.Record, ws string) bool { return d.Away != nil && d.Away(rec, ws) }

// removeAway removes the checkout of run, on another machine, with all its environment keeps of it, and
// the copy of its commits a reviewer read here (reviewTree). What could not be is an error, for the next
// refresh to try again.
func (d Deps) removeAway(run environment.Placed) error {
	if left := d.Environment.Remove(run); len(left) > 0 {
		return errors.New(strings.Join(left, "; "))
	}
	if d.PublisherDir == "" {
		return nil
	}
	return os.RemoveAll(d.reviewTree(run))
}

// jjRemove snapshots ws when it is there, stale or not, so its last edits are in a commit, forgets
// it in project, and deletes it. The workspace's name is ws's, as dispatch names it. Forgetting
// a workspace already forgotten is not an error, so a deletion that failed is retried whole.
func (d under) jjRemove(ctx context.Context, project, ws string, there bool) error {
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
func (d under) gitRemove(ctx context.Context, project, ws string, there bool) error {
	if !there {
		_, err := d.Git(ctx, "-C", project, "worktree", "prune")
		return err
	}
	_, err := d.Git(ctx, "-C", project, "worktree", "remove", ws)
	return err
}
