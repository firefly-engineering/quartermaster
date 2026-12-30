package tracker

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Runner runs gh with args and returns its standard output. A run that fails returns an error
// whose text names the command and what it wrote, which GitHub passes on behind a `gh: `
// prefix.
type Runner = func(ctx context.Context, args ...string) ([]byte, error)

// GitHub is a Tracker over the gh CLI.
type GitHub struct {
	as func(project string) (identity string, run Runner)
}

// NewGitHub is a GitHub that runs gh through run. A nil run is a gh that is not available,
// which every call reports.
func NewGitHub(run Runner) *GitHub {
	return &GitHub{as: func(string) (string, Runner) { return "", run }}
}

// NewGitHubAs is a GitHub that makes each call as the identity of the project it is about: as gives the
// identity's name, "" for the default one, and how gh runs under it, for an owner/repo, or for the
// `<owner>/*` of a call about all of an owner's repos.
func NewGitHubAs(as func(project string) (identity string, run Runner)) *GitHub {
	return &GitHub{as: as}
}

// Identified is a tracker that does not read every project as the same identity. GitHub implements it.
type Identified interface {
	// Identity names the identity project, an owner/repo or `<owner>/*`, is read as.
	Identity(project string) string
}

var _ Identified = (*GitHub)(nil)

// Identity implements Identified.
func (g *GitHub) Identity(project string) string {
	name, _ := g.as(project)
	return name
}

// AsOwner reports whether t, a tracker, reads repo as it does owner's repos at large: a read of
// all of the owner's repos may not see one that it reads as another identity.
func AsOwner(t any, repo, owner string) bool {
	i, ok := t.(Identified)
	return !ok || i.Identity(repo) == i.Identity(ofOwner(owner))
}

// OwnerIdentity names the identity that t, a tracker, reads all of owner's repos as, "" for the default one.
func OwnerIdentity(t any, owner string) string {
	if i, ok := t.(Identified); ok {
		return i.Identity(ofOwner(owner))
	}
	return ""
}

// ofOwner is the project of a call about all of owner's repos.
func ofOwner(owner string) string { return owner + "/*" }

var (
	_ Tracker       = (*GitHub)(nil)
	_ PrivacyReader = (*GitHub)(nil)
)

// Private reports whether repo, owner/repo, is not public, as repo's identity reads it.
// An organization's internal one is private too.
func (g *GitHub) Private(ctx context.Context, repo string) (bool, error) {
	out, err := g.gh(ctx, repo, "api", "repos/"+repo)
	if err != nil {
		return false, err
	}
	var r struct {
		Private *bool `json:"private"`
	}
	if err := json.Unmarshal(out, &r); err != nil {
		return false, fmt.Errorf("gh: %s: %w", repo, err)
	}
	if r.Private == nil {
		return false, fmt.Errorf("gh: %s: whether it is private is not said", repo)
	}
	return *r.Private, nil
}

// closedByFields is what says what closed an issue, a commit or a PR, and closedEvents reads it.
const closedByFields = `timelineItems(itemTypes: [CLOSED_EVENT], last: 1) {
  nodes { ... on ClosedEvent { closer { __typename ... on Commit { url } ... on PullRequest { url } } } }
}`

type closedEvents struct {
	Nodes []struct {
		Closer *struct {
			URL string `json:"url"`
		} `json:"closer"`
	} `json:"nodes"`
}

// closer is the URL of what last closed the issue, "" when none is recorded.
func (e closedEvents) closer() string {
	if n := e.Nodes; len(n) > 0 && n[len(n)-1].Closer != nil {
		return n[len(n)-1].Closer.URL
	}
	return ""
}

// closerQuery asks GitHub what closed an issue, a commit or a PR, which the REST issue has no
// field for.
const closerQuery = `query($owner: String!, $name: String!, $number: Int!) {
  repository(owner: $owner, name: $name) {
    issue(number: $number) {
      ` + closedByFields + `
    }
  }
}`

type labelNodes struct {
	Nodes []struct {
		Name string `json:"name"`
	} `json:"nodes"`
}

// restIssue is GitHub's REST answer for an issue, which is also its answer for a PR.
type restIssue struct {
	Title       string `json:"title"`
	Body        string `json:"body"`
	State       string `json:"state"`
	StateReason string `json:"state_reason"`
	URL         string `json:"html_url"`
	Labels      []struct {
		Name string `json:"name"`
	} `json:"labels"`
	PullRequest *struct {
		MergedAt *time.Time `json:"merged_at"`
	} `json:"pull_request"`
	SubIssues struct {
		Total int `json:"total"`
	} `json:"sub_issues_summary"`
}

// closerReply is gh's answer to closerQuery.
type closerReply struct {
	Data struct {
		Repository *struct {
			Issue *struct {
				TimelineItems closedEvents `json:"timelineItems"`
			} `json:"issue"`
		} `json:"repository"`
	} `json:"data"`
}

// github refuses a Linear, Jira or beadwork ref, which gh cannot name.
func github(ref Ref) error {
	switch {
	case ref.Linear():
		return fmt.Errorf("gh: %s is a Linear ref", ref)
	case ref.Jira():
		return fmt.Errorf("gh: %s is a Jira ref", ref)
	case ref.Beadwork():
		return fmt.Errorf("gh: %s is a beadwork ref", ref)
	}
	return nil
}

// gh runs gh as the identity of project, an owner/repo or ofOwner's.
func (g *GitHub) gh(ctx context.Context, project string, args ...string) ([]byte, error) {
	_, run := g.as(project)
	if run == nil {
		return nil, errors.New("gh: not available")
	}
	out, err := run(ctx, args...)
	if err != nil {
		return nil, fmt.Errorf("gh: %w", err)
	}
	return out, nil
}

// Issue reads ref with one REST read, `gh api repos/<repo>/issues/<n>`, as an issue or as a PR.
// A read of what has not changed is a 304 once the caller has put a ghcache in front of gh, and
// costs no rate limit. An issue that is closed costs one GraphQL call more, for what closed it.
func (g *GitHub) Issue(ctx context.Context, ref Ref) (Issue, error) {
	if err := github(ref); err != nil {
		return Issue{}, err
	}
	out, err := g.gh(ctx, ref.Repo, "api", "repos/"+ref.Repo+"/issues/"+strconv.Itoa(ref.N))
	if err != nil {
		if strings.Contains(err.Error(), "HTTP 404") {
			return Issue{}, fmt.Errorf("%s is not on GitHub: %w", ref, ErrNotFound)
		}
		return Issue{}, err
	}
	var x restIssue
	if err := json.Unmarshal(out, &x); err != nil {
		return Issue{}, fmt.Errorf("gh: %s: %w", ref, err)
	}
	is := Issue{Ref: ref, Title: x.Title, Body: x.Body, URL: x.URL, PullRequest: x.PullRequest != nil, SubIssues: x.SubIssues.Total}
	for _, l := range x.Labels {
		is.Labels = append(is.Labels, l.Name)
	}
	switch {
	case x.State == "open":
		is.State = Open
	case x.State == "closed" && is.PullRequest && x.PullRequest.MergedAt != nil:
		is.State = Merged
	case x.State == "closed":
		is.State = Closed
	default:
		return Issue{}, fmt.Errorf("gh: %s is %s", ref, x.State)
	}
	if is.State == Closed && !is.PullRequest {
		is.Reason = Reason(strings.ToLower(x.StateReason))
		if is.ClosedBy, err = g.closedBy(ctx, ref); err != nil {
			return Issue{}, err
		}
	}
	return is, nil
}

// closedBy is the URL of the commit or PR that closed issue ref, "" when none is recorded.
func (g *GitHub) closedBy(ctx context.Context, ref Ref) (string, error) {
	owner, name, _ := strings.Cut(ref.Repo, "/")
	out, err := g.gh(ctx, ref.Repo, "api", "graphql", "-f", "query="+closerQuery, "-f", "owner="+owner, "-f", "name="+name,
		"-F", "number="+strconv.Itoa(ref.N))
	if err != nil {
		return "", err
	}
	var r closerReply
	if err := json.Unmarshal(out, &r); err != nil {
		return "", fmt.Errorf("gh: %s: %w", ref, err)
	}
	if r.Data.Repository == nil || r.Data.Repository.Issue == nil {
		return "", fmt.Errorf("%s is not on GitHub: %w", ref, ErrNotFound)
	}
	return r.Data.Repository.Issue.TimelineItems.closer(), nil
}

// listed is one element of `gh issue list --json`.
type listed struct {
	Number int    `json:"number"`
	Title  string `json:"title"`
	Body   string `json:"body"`
	URL    string `json:"url"`
	Labels []struct {
		Name string `json:"name"`
	} `json:"labels"`
	Assignees []struct {
		Login string `json:"login"`
	} `json:"assignees"`
	State string `json:"state"` // only a changes listing asks for it: gh's "OPEN" or "CLOSED"
	// BlockedBy is the issues that block this one, `gh issue list`'s only.
	BlockedBy struct {
		Nodes []struct {
			Number int    `json:"number"`
			State  string `json:"state"`
			URL    string `json:"url"`
		} `json:"nodes"`
	} `json:"blockedBy"`
	// Parent is this issue's direct sub-issue parent, `gh issue list`'s only.
	Parent *struct {
		URL string `json:"url"`
	} `json:"parent"`
}

// parent is l's direct parent as a Ref, zero when none or when its URL names no issue.
func (l listed) parent() Ref {
	if l.Parent == nil {
		return Ref{}
	}
	r, ok := RefFromURL(l.Parent.URL)
	if !ok {
		return Ref{}
	}
	return r
}

// blockers are l's blockers as Blockers, the ones whose URL names no issue dropped.
func (l listed) blockers() []Blocker {
	var out []Blocker
	for _, n := range l.BlockedBy.Nodes {
		r, ok := RefFromURL(n.URL)
		if !ok {
			continue
		}
		st := Open
		if strings.EqualFold(n.State, "CLOSED") {
			st = Closed
		}
		out = append(out, Blocker{Ref: r, State: st})
	}
	return out
}

// readyLimit is the most issues one `gh issue list` of Ready reads.
const readyLimit = 200

// Ready runs `gh issue list` for project's open issues labelled Label, up to 200. `--assignee`
// takes one login, so a filter of several runs it once per login, `@me` for Me, and merges the
// lists newest first, as gh orders one, without duplicates. Filtering server-side keeps the
// limit on the issues that pass, where filtering one unfiltered list would apply it before.
// Filter.GitHub goes to every run as `--search`, narrowed (see narrowed).
// shortcut: issues past the first 200 (per login) are not listed; page with `gh api` once a
// project keeps more than that ready at once.
//
// With Filter.Since set it lists the changes instead (see list); a list that fills the limit is
// an error wrapping ErrTruncated, as the changes may be more than it read.
func (g *GitHub) Ready(ctx context.Context, project string, filter Filter) ([]Issue, error) {
	changes := !filter.Since.IsZero()
	var base []string
	q := strings.TrimSpace(filter.GitHub)
	switch {
	case changes:
		base = []string{"--search", sinceQuery(q, filter.Since)}
	case q != "":
		base = []string{"--search", narrowed(q)}
	}
	list := func(extra ...string) ([]Issue, error) { return g.list(ctx, project, changes, extra...) }
	if len(filter.Assignees) == 0 {
		return list(base...)
	}
	var issues []Issue
	seen := map[Ref]bool{}
	for _, login := range filter.Assignees {
		if login == Me {
			login = "@me"
		}
		some, err := list(append(slices.Clone(base), "--assignee", login)...)
		if err != nil {
			return nil, err
		}
		for _, is := range some {
			if !seen[is.Ref] {
				seen[is.Ref] = true
				issues = append(issues, is)
			}
		}
	}
	if len(filter.Assignees) > 1 {
		slices.SortStableFunc(issues, func(a, b Issue) int { return cmp.Compare(b.Ref.N, a.Ref.N) })
	}
	return issues, nil
}

// sinceQuery is the search of a changes listing: query (when set) wrapped so it can only narrow,
// and the update time at or after since.
func sinceQuery(query string, since time.Time) string {
	u := "updated:>=" + since.UTC().Format(time.RFC3339)
	if query == "" {
		return u
	}
	return "(" + query + ") " + u
}

// narrowed is query wrapped so it can only narrow. gh ANDs --search with --label, --assignee and
// its own `state:open`, but drops that state when the query itself has a closed or merged
// clause (`is:closed`), which would widen the list to closed issues. Parenthesised, a query
// with an OR cannot escape the `is:open` that follows; with `is:closed` the two contradict and
// match nothing.
// See https://github.com/cli/cli/blob/v2.101.0/pkg/cmd/issue/list/list.go (QueryHasStateClause)
// and pkg/cmd/pr/shared/params.go (SearchQueryBuild).
func narrowed(query string) string { return "(" + query + ") is:open" }

// list runs one `gh issue list` of project's open issues labelled Label, with extra args. With
// changes it lists the issues the extra search selects in any state, labelled or not, and fills
// each one's State (see Filter.Since).
func (g *GitHub) list(ctx context.Context, project string, changes bool, extra ...string) ([]Issue, error) {
	const readyFields = "number,title,body,url,labels,assignees,blockedBy,parent"
	args := []string{"issue", "list", "-R", project, "--label", Label, "--state", "open",
		"--limit", strconv.Itoa(readyLimit), "--json", readyFields}
	if changes {
		args = []string{"issue", "list", "-R", project, "--state", "all",
			"--limit", strconv.Itoa(readyLimit), "--json", readyFields + ",state"}
	}
	args = append(args, extra...)
	out, err := g.gh(ctx, project, args...)
	if err != nil {
		return nil, err
	}
	var ls []listed
	if err := json.Unmarshal(out, &ls); err != nil {
		return nil, fmt.Errorf("gh: %s: %w", project, err)
	}
	if changes && len(ls) >= readyLimit {
		return nil, fmt.Errorf("gh: %s: %d or more changes, more than one list reads: %w", project, readyLimit, ErrTruncated)
	}
	issues := make([]Issue, 0, len(ls))
	for _, l := range ls {
		// A search with a stray `)` can escape narrowed and add another repo's issues: drop them.
		if r, ok := RefFromURL(l.URL); !ok || !strings.EqualFold(r.Repo, project) {
			continue
		}
		is := Issue{Ref: Ref{Repo: project, N: l.Number}, Title: l.Title, Body: l.Body, URL: l.URL, State: Open,
			BlockedBy: l.blockers(), Parent: l.parent()}
		if changes && strings.EqualFold(l.State, "CLOSED") {
			is.State = Closed
		}
		for _, lb := range l.Labels {
			is.Labels = append(is.Labels, lb.Name)
		}
		for _, a := range l.Assignees {
			is.Assignees = append(is.Assignees, a.Login)
		}
		issues = append(issues, is)
	}
	return issues, nil
}

// triageListed is one element of `gh issue list --json` for Triage.
type triageListed struct {
	listed
	Author   struct{ Login string } `json:"author"`
	Comments []struct {
		Author    struct{ Login string } `json:"author"`
		Body      string                 `json:"body"`
		CreatedAt time.Time              `json:"createdAt"`
	} `json:"comments"`
	SubIssues struct {
		Total int `json:"total"`
	} `json:"subIssuesSummary"`
}

// Triage first checks `gh api repos/<project>` for `has_issues` (a 304 through ghcache when
// unchanged, costing no rate limit); when issues are disabled, it returns none and no error
// without running `gh issue list`. Otherwise it runs two `gh issue list` of project's open
// issues, up to 200 each: those labelled neither Label, LabelHuman, LabelNeedsInfo nor
// LabelWontfix, which are the unlabelled ones, less the epic parents (NeedsTriage), and the
// LabelTriage ones, then those labelled LabelNeedsInfo, kept when their reporter replied
// (ReporterReplied). The first is a search of
// negated labels, which GitHub ANDs with gh's own `state:open` and `repo:`; the second filters
// server-side with --label. Like Ready, it drops any issue of another repo, and it never lists
// a PR.
// shortcut: issues past the first 200 of either list are not seen, and a needs-info issue's
// comments are gh's first page; page with `gh api` once a project outgrows that.
func (g *GitHub) Triage(ctx context.Context, project string) ([]Issue, error) {
	enabled, err := g.hasIssues(ctx, project)
	if err != nil {
		return nil, err
	}
	if !enabled {
		return nil, nil
	}
	search := "-label:" + Label + " -label:" + LabelHuman + " -label:" + LabelNeedsInfo + " -label:" + LabelWontfix
	issues, err := g.triageList(ctx, project, "--search", search)
	if err != nil {
		return nil, err
	}
	info, err := g.triageList(ctx, project, "--label", LabelNeedsInfo)
	if err != nil {
		return nil, err
	}
	return append(issues, info...), nil
}

// hasIssues reports whether project's GitHub repo has issues enabled, read with one REST read
// (`gh api repos/<project>`), which a ghcache turns into a 304 when unchanged.
func (g *GitHub) hasIssues(ctx context.Context, project string) (bool, error) {
	out, err := g.gh(ctx, project, "api", "repos/"+project)
	if err != nil {
		return false, err
	}
	var repo struct {
		HasIssues *bool `json:"has_issues"`
	}
	if err := json.Unmarshal(out, &repo); err != nil {
		return false, fmt.Errorf("gh: %s: %w", project, err)
	}
	if repo.HasIssues == nil {
		return false, fmt.Errorf("gh: %s: no has_issues field", project)
	}
	return *repo.HasIssues, nil
}

// triageList runs one `gh issue list` of open issues with extra args and keeps those NeedsTriage.
func (g *GitHub) triageList(ctx context.Context, project string, extra ...string) ([]Issue, error) {
	args := append([]string{"issue", "list", "-R", project, "--state", "open", "--limit", "200",
		"--json", "number,title,body,url,labels,author,comments,subIssuesSummary"}, extra...)
	out, err := g.gh(ctx, project, args...)
	if err != nil {
		return nil, err
	}
	var ls []triageListed
	if err := json.Unmarshal(out, &ls); err != nil {
		return nil, fmt.Errorf("gh: %s: %w", project, err)
	}
	var issues []Issue
	for _, l := range ls {
		if r, ok := RefFromURL(l.URL); !ok || !strings.EqualFold(r.Repo, project) {
			continue
		}
		is := Issue{Ref: Ref{Repo: project, N: l.Number}, Title: l.Title, Body: l.Body, URL: l.URL, State: Open, SubIssues: l.SubIssues.Total}
		for _, lb := range l.Labels {
			is.Labels = append(is.Labels, lb.Name)
		}
		if slices.ContainsFunc(is.Labels, func(s string) bool { return strings.EqualFold(s, LabelNeedsInfo) }) {
			is.Author = l.Author.Login
			for _, c := range l.Comments {
				is.Comments = append(is.Comments, Comment{Author: c.Author.Login, Text: c.Body, At: c.CreatedAt})
			}
		}
		if NeedsTriage(is) {
			issues = append(issues, is)
		}
	}
	return issues, nil
}

// Comment runs `gh issue comment`.
func (g *GitHub) Comment(ctx context.Context, ref Ref, body string) error {
	if err := github(ref); err != nil {
		return err
	}
	_, err := g.gh(ctx, ref.Repo, "issue", "comment", strconv.Itoa(ref.N), "-R", ref.Repo, "--body", body)
	return err
}

// SetLabel runs `gh issue edit` with --add-label or --remove-label.
func (g *GitHub) SetLabel(ctx context.Context, ref Ref, label string, on bool) error {
	if err := github(ref); err != nil {
		return err
	}
	flag := "--remove-label"
	if on {
		flag = "--add-label"
	}
	_, err := g.gh(ctx, ref.Repo, "issue", "edit", strconv.Itoa(ref.N), "-R", ref.Repo, flag, label)
	return err
}

// SetState runs `gh issue reopen`, or `gh issue close` with --reason.
func (g *GitHub) SetState(ctx context.Context, ref Ref, state State, reason Reason) error {
	if err := github(ref); err != nil {
		return err
	}
	n := strconv.Itoa(ref.N)
	switch state {
	case Open:
		_, err := g.gh(ctx, ref.Repo, "issue", "reopen", n, "-R", ref.Repo)
		return err
	case Closed:
		args := []string{"issue", "close", n, "-R", ref.Repo}
		switch reason {
		case "":
		case Completed:
			args = append(args, "--reason", "completed")
		case NotPlanned:
			args = append(args, "--reason", "not planned")
		case Duplicate:
			args = append(args, "--reason", "duplicate")
		default:
			return fmt.Errorf("gh: %s: cannot close as %q", ref, reason)
		}
		_, err := g.gh(ctx, ref.Repo, args...)
		return err
	}
	return fmt.Errorf("gh: %s: cannot set state %s", ref, state)
}
