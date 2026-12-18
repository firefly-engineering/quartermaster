package automerge

import (
	"context"
	"fmt"
	"strings"

	"github.com/firefly-engineering/quartermaster/bosun/internal/config"
	"github.com/firefly-engineering/quartermaster/internal/tracker"
)

// TaskRef is the private task a dispatch branch names, `bw-a1b2`, as `beadwork:<repo>/<task>`.
// The branch has to be a valid beadwork task id (tracker.ValidTask); a dispatch lowercases the
// id, and beadwork generates lowercase ids, so the branch is the task id as it stands. bosun
// does not know the project's beadwork prefix: a branch of the right shape that is no task of
// the project is the tracker's unknown task. The error says why the branch maps to no task.
func TaskRef(repo, branch string, private bool) (tracker.Ref, error) {
	if !private {
		return tracker.Ref{}, fmt.Errorf("the project has no private tracker")
	}
	ref := tracker.Ref{Repo: repo, Task: branch}
	if !tracker.ValidTask(branch) || !ref.Valid() {
		return tracker.Ref{}, fmt.Errorf("branch %s is no private task id", branch)
	}
	return ref, nil
}

// NoteTaskRef is the private task a note's work item names for branch, read from the ref the
// item's title links (`beadwork:o/r/bw-a1b2.1`), for a dispatch branch that is no task id as it
// stands: a child task's `.` is a `-` in its checkout and branch (tracker.TaskName), so
// `bw-a1b2-1` alone cannot say `bw-a1b2.1`. ok is false for no ref, any other tracker's ref, a
// task of another repo, or a task whose dispatch name is not the branch; the branch then maps
// by its shape. The note is trusted only for the project's own repo's beadwork tasks.
func NoteTaskRef(repo, branch, noteRef string) (ref tracker.Ref, ok bool) {
	if noteRef == "" {
		return tracker.Ref{}, false
	}
	ref, err := tracker.ParseRef(noteRef, "")
	if err != nil || ref.Task == "" || ref.Repo != repo || tracker.TaskName(ref.Task) != branch {
		return tracker.Ref{}, false
	}
	return ref, true
}

// readIssue fills pr's issue labels from the issue its non-GitHub branch names, or says in
// IssueUnread why they could not be read: the label gates fail closed on that.
//
// The order is fixed: a branch that maps to a Linear issue (the project's team key, then a
// number) is Linear's, whatever else it could be; one that does not is tried as a private task.
// Linear goes first because its test is the narrower, and its team key is configured. A branch
// that is both (a beadwork prefix equal to the team key, with a numeric suffix) is therefore
// read as Linear. The choice is made on the branch's shape alone, never on whether the issue
// exists, so a missing issue does not fall through to the other tracker.
//
// Before all that, a project with a private tracker takes the task from today's note: the
// beadwork ref of the work item whose `fresh` dispatch checkout is the branch (noteRef, "" for
// none; see NoteTaskRef). It wins over the shape, so a child task's branch maps to its task.
func (p Pass) readIssue(ctx context.Context, repo string, proj config.Project, pr *PR, noteRef string) {
	if proj.Private != nil {
		if ref, ok := NoteTaskRef(repo, pr.Head, noteRef); ok {
			p.read(ctx, p.Beadwork, "private tracker", ref, pr)
			return
		}
	}
	ref, lerr := LinearRef(pr.Head, proj.Linear)
	if lerr == nil {
		p.read(ctx, p.Linear, "Linear", ref, pr)
		return
	}
	if proj.Private == nil && !tracker.ValidTask(pr.Head) {
		pr.IssueUnread = lerr.Error()
		return
	}
	ref, terr := TaskRef(repo, pr.Head, proj.Private != nil)
	if terr != nil {
		pr.IssueUnread = lerr.Error() + "; " + terr.Error()
		return
	}
	p.read(ctx, p.Beadwork, "private tracker", ref, pr)
}

// read reads ref through t, which is nil when the pass has no access to that tracker.
func (p Pass) read(ctx context.Context, t tracker.Tracker, what string, ref tracker.Ref, pr *PR) {
	if t == nil {
		pr.IssueUnread = "no " + what + " access for " + ref.String()
		return
	}
	is, err := t.Issue(ctx, ref)
	if err != nil {
		pr.IssueUnread = fmt.Sprintf("reading %s: %v", ref, err)
		return
	}
	// A tracker that syncs before reading (beadwork) reports a failed sync as a warning, and
	// its labels may then be stale: a no-automerge added elsewhere would be missed. Hold.
	if w, ok := t.(interface{ Warnings() []string }); ok {
		if ws := w.Warnings(); len(ws) > 0 {
			pr.IssueUnread = fmt.Sprintf("reading %s: its labels may be stale: %s", ref, strings.Join(ws, "; "))
			return
		}
	}
	pr.IssueLabels, pr.IssueUnread = is.Labels, ""
}
