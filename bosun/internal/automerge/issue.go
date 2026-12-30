package automerge

import (
	"context"
	"fmt"
	"strings"

	"github.com/firefly-engineering/quartermaster/bosun/internal/config"
	"github.com/firefly-engineering/quartermaster/internal/tracker"
	"github.com/firefly-engineering/quartermaster/internal/vocab"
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
// stands: a child task's `.` is a `-` in its checkout and branch (vocab.Branch), so
// `bw-a1b2-1` alone cannot say `bw-a1b2.1`. ok is false for no ref, any other tracker's ref, a
// task of another repo, or a task whose dispatch name is not the branch; the branch then maps
// by its shape. The note is trusted only for the project's own repo's beadwork tasks.
func NoteTaskRef(repo, branch, noteRef string) (ref tracker.Ref, ok bool) {
	if noteRef == "" {
		return tracker.Ref{}, false
	}
	ref, err := tracker.ParseRef(noteRef, "")
	if err != nil || ref.Task == "" || ref.Repo != repo || vocab.Branch(ref) != branch {
		return tracker.Ref{}, false
	}
	return ref, true
}

// matchBatch reports whether branch comes from one of the batch checkouts in batches: exact
// match, `<batch>/...`, or `<batch>-...` (excluding bosun's `-again-` retry id suffix). When
// more than one matches, the longest batch name wins; rest is the part after the separator.
func matchBatch(batches map[string][]string, branch string) (batch, rest string, ok bool) {
	for b := range batches {
		if b == "" || len(b) <= len(batch) {
			continue
		}
		switch {
		case branch == b:
			batch, rest, ok = b, "", true
		case strings.HasPrefix(branch, b+"/"):
			if r := branch[len(b)+1:]; r != "" {
				batch, rest, ok = b, r, true
			}
		case strings.HasPrefix(branch, b+"-"):
			if r := branch[len(b)+1:]; r != "" && !strings.HasPrefix(r, "again-") {
				batch, rest, ok = b, r, true
			}
		}
	}
	return batch, rest, ok
}

// linearMatches reports whether ref is a Linear issue of src's workspace and team.
func linearMatches(ref tracker.Ref, src *config.LinearSource) bool {
	if src == nil || !ref.Linear() {
		return false
	}
	ws, team, err := tracker.ParseTeam(src.Team)
	return err == nil && strings.EqualFold(ref.Workspace, ws) && strings.EqualFold(ref.Team, team)
}

// jiraMatches reports whether ref is a ticket of src's Jira project.
func jiraMatches(ref tracker.Ref, src *config.JiraSource) bool {
	if src == nil || !ref.Jira() {
		return false
	}
	site, key, err := tracker.ParseJiraProject(src.Project)
	return err == nil && ref.Site == site && ref.Team == key
}

// keyed is the issue or ticket that branch names by its key, `eng-412`, on the project's Linear team
// or Jira project, of which it has one at most, with the tracker that reads it.
func (p Pass) keyed(branch string, proj config.Project) (tracker.Ref, tracker.Tracker, string, error) {
	if proj.Jira != nil {
		ref, err := JiraRef(branch, proj.Jira)
		return ref, p.Jira, "Jira", err
	}
	ref, err := LinearRef(branch, proj.Linear)
	return ref, p.Linear, "Linear", err
}

// readIssue fills pr's issue labels from the issue its non-GitHub branch names, or says in
// IssueUnread why they could not be read: the label gates fail closed on that.
//
// The order is fixed: a branch that maps to a Linear issue (the project's team key, then a
// number) is Linear's, whatever else it could be; one that does not is tried as a private task.
// Linear goes first because its test is the narrower, and its team key is configured. A branch
// that is both (a beadwork prefix equal to the team key, with a numeric suffix) is therefore
// read as Linear. The choice is made on the branch's shape alone, never on whether the issue
// exists, so a missing issue does not fall through to the other tracker. A Jira ticket is told as a
// Linear issue is, for a project that names a Jira project in place of a team.
//
// Before all that, noteRef (from the watched record's ref, "" for none) resolves the issue when
// it belongs to this project: a beadwork child task via NoteTaskRef, a GitHub issue of repo, or
// a Linear issue of proj.Linear, or a ticket of proj.Jira. A branch from a batch checkout (batches) then checks its suffix
// as a GitHub, Linear or Jira issue, or else reads every member ref of the batch so any member label
// holds the stack.
func (p Pass) readIssue(ctx context.Context, repo string, proj config.Project, pr *PR, noteRef string, batches map[string][]string) {
	if noteRef != "" {
		if ref, err := tracker.ParseRef(noteRef, ""); err == nil {
			switch {
			case ref.Beadwork():
				if proj.Private != nil && ref.Repo == repo && vocab.Branch(ref) == pr.Head {
					pr.IssueLabels, pr.IssueUnread = p.read(ctx, p.Beadwork, "private tracker", ref)
					return
				}
			case ref.GitHub() && strings.EqualFold(ref.Repo, repo):
				pr.IssueLabels, pr.IssueUnread = p.readGitHub(ctx, repo, ref.N)
				return
			case linearMatches(ref, proj.Linear):
				pr.IssueLabels, pr.IssueUnread = p.read(ctx, p.Linear, "Linear", ref)
				return
			case jiraMatches(ref, proj.Jira):
				pr.IssueLabels, pr.IssueUnread = p.read(ctx, p.Jira, "Jira", ref)
				return
			}
		}
	}
	if batch, rest, ok := matchBatch(batches, pr.Head); ok {
		if n, ok := IssueOf(rest); ok {
			pr.IssueLabels, pr.IssueUnread = p.readGitHub(ctx, repo, n)
			return
		}
		if ref, trk, what, err := p.keyed(rest, proj); err == nil {
			pr.IssueLabels, pr.IssueUnread = p.read(ctx, trk, what, ref)
			return
		}
		if members := batches[batch]; len(members) > 0 {
			p.readBatchRefs(ctx, repo, proj, members, pr)
			return
		}
	}
	ref, trk, what, lerr := p.keyed(pr.Head, proj)
	if lerr == nil {
		pr.IssueLabels, pr.IssueUnread = p.read(ctx, trk, what, ref)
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
	pr.IssueLabels, pr.IssueUnread = p.read(ctx, p.Beadwork, "private tracker", ref)
}

// readRef reads the labels of ref against repo and proj, returning an unread reason when ref
// does not belong to the project or its tracker cannot be read.
func (p Pass) readRef(ctx context.Context, repo string, proj config.Project, ref tracker.Ref) (labels []string, unread string) {
	switch {
	case ref.Beadwork():
		if proj.Private == nil || !strings.EqualFold(ref.Repo, repo) {
			return nil, fmt.Sprintf("batch member %s does not belong to %s's private tracker", ref, repo)
		}
		return p.read(ctx, p.Beadwork, "private tracker", ref)
	case ref.Linear():
		if !linearMatches(ref, proj.Linear) {
			return nil, fmt.Sprintf("batch member %s does not match the project's Linear team", ref)
		}
		return p.read(ctx, p.Linear, "Linear", ref)
	case ref.Jira():
		if !jiraMatches(ref, proj.Jira) {
			return nil, fmt.Sprintf("batch member %s is not of the project's Jira project", ref)
		}
		return p.read(ctx, p.Jira, "Jira", ref)
	case strings.EqualFold(ref.Repo, repo):
		return p.readGitHub(ctx, repo, ref.N)
	default:
		return nil, fmt.Sprintf("batch member %s does not belong to %s", ref, repo)
	}
}

// readGitHub reads GitHub issue n of repo, returning an unread reason on error.
func (p Pass) readGitHub(ctx context.Context, repo string, n int) ([]string, string) {
	labels, err := p.GitHub.IssueLabels(ctx, repo, n)
	if err != nil {
		return nil, fmt.Sprintf("reading %s#%d: %v", repo, n, err)
	}
	return labels, ""
}

// readBatchRefs reads every member ref of a batch and unions their labels onto pr; any member
// whose labels cannot be read fails closed via IssueUnread.
func (p Pass) readBatchRefs(ctx context.Context, repo string, proj config.Project, refs []string, pr *PR) {
	var all []string
	for _, raw := range refs {
		ref, err := tracker.ParseRef(raw, "")
		if err != nil {
			pr.IssueUnread = fmt.Sprintf("batch member %q: %v", raw, err)
			return
		}
		labels, unread := p.readRef(ctx, repo, proj, ref)
		if unread != "" {
			pr.IssueUnread = unread
			return
		}
		all = append(all, labels...)
	}
	pr.IssueLabels, pr.IssueUnread = all, ""
}

// read reads ref through t, which is nil when the pass has no access to that tracker.
func (p Pass) read(ctx context.Context, t tracker.Tracker, what string, ref tracker.Ref) ([]string, string) {
	if t == nil {
		return nil, "no " + what + " access for " + ref.String()
	}
	is, err := t.Issue(ctx, ref)
	if err != nil {
		return nil, fmt.Sprintf("reading %s: %v", ref, err)
	}
	// A tracker that syncs before reading (beadwork) reports a failed sync as a warning, and
	// its labels may then be stale: a no-automerge added elsewhere would be missed. Hold.
	if w, ok := t.(interface{ Warnings() []string }); ok {
		if ws := w.Warnings(); len(ws) > 0 {
			return nil, fmt.Sprintf("reading %s: its labels may be stale: %s", ref, strings.Join(ws, "; "))
		}
	}
	return is.Labels, ""
}
