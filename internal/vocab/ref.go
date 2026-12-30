package vocab

import (
	"net/url"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/firefly-engineering/quartermaster/internal/tracker"
)

// RecordID is the id of the record of ref, the record's file name `items/<id>.md` and its lookup key
// (ADR 0021). It is lowercase letters, digits and `-`, and derived from the ref alone:
//
//   - GitHub, `owner/repo#N`: `<repo>-<N>`, the repo name only, lowercased, any run of other
//     characters turned into one `-`: `quartermaster-268`.
//   - Linear, `<workspace>/<TEAM>-<N>`: `<workspace>-<team>-<N>`, lowercased: `acme-eng-412`.
//   - Jira, `jira:<site>/<KEY>-<N>`: `jira-<site>-<key>-<N>`, lowercased: `jira-acme-eng-412`.
//   - beadwork, `beadwork:owner/repo/<task>`: `beadwork-<task>`, the task lowercased with any
//     other character turned into `-`: `beadwork-bw-a1b2`.
//
// Two GitHub repos of different owners with one name share an id, `web-12` for `a/web#12` and
// `b/web#12`. The first to be created keeps RecordID; the store gives the second
// QualifiedRecordID. A ref that is not valid has no id: RecordID returns "".
func RecordID(ref tracker.Ref) string {
	if !ref.Valid() {
		return ""
	}
	switch {
	case ref.Beadwork():
		return "beadwork-" + tracker.TaskName(ref.Task)
	case ref.Linear():
		return Dashed(ref.Workspace + "-" + ref.Key())
	case ref.Jira():
		return Dashed("jira-" + ref.Site + "-" + ref.Key())
	}
	_, name, _ := strings.Cut(ref.Repo, "/")
	return Dashed(name) + "-" + strconv.Itoa(ref.N)
}

// QualifiedRecordID is the id a record takes when RecordID is another ref's: the owner joins the name,
// `<owner>-<repo>-<N>` (`b-web-12`), and a beadwork task's repo does too,
// `beadwork-<owner>-<repo>-<task>`. A Linear ref's id names its workspace
// already, and a Jira ref's its site, so their QualifiedRecordID is RecordID. "" for an invalid ref.
func QualifiedRecordID(ref tracker.Ref) string {
	if !ref.Valid() {
		return ""
	}
	switch {
	case ref.Linear(), ref.Jira():
		return RecordID(ref)
	case ref.Beadwork():
		return "beadwork-" + Dashed(ref.Repo) + "-" + tracker.TaskName(ref.Task)
	}
	return Dashed(ref.Repo) + "-" + strconv.Itoa(ref.N)
}

// Dashed lowercases s, turning each run of characters outside letters and digits into one `-`
// and trimming the ends.
func Dashed(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(s) {
		switch {
		case r >= 'a' && r <= 'z' || r >= '0' && r <= '9':
			b.WriteRune(r)
		case b.Len() > 0 && !strings.HasSuffix(b.String(), "-"):
			b.WriteByte('-')
		}
	}
	return strings.Trim(b.String(), "-")
}

// IssueBranchPrefix starts the branch of a GitHub issue: issue-<N>.
const IssueBranchPrefix = "issue-"

// Branch names a ref's work: the workspace directory, jj workspace and git branch of its fresh
// dispatch (spec §9.2). It is issue-<N> for a GitHub issue, a Linear issue's lowercased
// identifier (eng-412), which Linear's GitHub integration links a PR from (ADR 0013), a Jira
// ticket's lowercased key, the same form (ADR 0034), and a
// beadwork task's id lowercased (bw-a1b2). "" for an invalid ref.
func Branch(ref tracker.Ref) string {
	switch {
	case !ref.Valid():
		return ""
	case ref.Beadwork():
		return tracker.TaskName(ref.Task)
	case ref.Linear(), ref.Jira():
		return strings.ToLower(ref.Key())
	}
	return IssueBranchPrefix + strconv.Itoa(ref.N)
}

// ReworkCheckoutSuffix ends the name of the checkout a run is reworked in (ADR 0029), beside the
// first one, which bears the branch's name alone. No record id and no branch of a ref holds a
// `+`.
const ReworkCheckoutSuffix = "+rework"

// CheckoutBranch is the branch the work in the fresh dispatch's checkout ws is published on: the
// checkout's name, a rework's without its suffix.
func CheckoutBranch(ws string) string {
	return strings.TrimSuffix(filepath.Base(ws), ReworkCheckoutSuffix)
}

// PRNumber is the number of the PR of repo that pr names, a record's `pr`: a URL
// (`https://github.com/owner/repo/pull/N`) or `owner/repo#N`. ok is false for any other text,
// and for a PR of another repo.
func PRNumber(pr, repo string) (int, bool) {
	pr = strings.TrimSpace(pr)
	var path string
	if r, num, ok := strings.Cut(pr, "#"); ok {
		path = r + "/pull/" + num
	} else if u, err := url.Parse(pr); err == nil && u.Host != "" {
		path = strings.Trim(u.Path, "/")
	}
	got, num, ok := strings.Cut(path, "/pull/")
	if !ok || !strings.EqualFold(got, repo) {
		return 0, false
	}
	n, err := strconv.Atoi(num)
	return n, err == nil && n > 0
}
