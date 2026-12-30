package tracker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
)

// OwnerReadyQuery asks for the ready issues of every repo of one owner at once.
type OwnerReadyQuery struct {
	// Owner is a GitHub user or organisation.
	Owner string
	// Filter narrows the issues, as it does Tracker.Ready's.
	Filter Filter
	// Since, when set, asks for the changes, as Filter.Since does for Tracker.Ready: every issue
	// of the owner's repos updated at or after Since, in any state and labelled or not (State and
	// Labels say what each is now). Assignees and Filter.GitHub still narrow it. Zero asks for the
	// open issues labelled Label. A changes listing that fills the search's limit is an error
	// wrapping ErrTruncated.
	Since time.Time
}

// OwnerReader lists an owner's ready issues across all its repos in one call: the seam behind
// bosun's `projects."<owner>/*"` tables, beside Tracker. Its GitHub implementation is one search,
// where Tracker.Ready is one list per repo.
type OwnerReader interface {
	// ReadyInOwner lists the owner's open issues labelled Label that pass the filter, each with
	// its Ref.Repo, in the search's order. Issues of archived repos are not listed. A result that
	// fills the search's limit is an error, wrapping ErrTruncated for a changes listing (q.Since
	// set); a search GitHub marked incomplete is an error too, wrapping ErrIncomplete (not
	// ErrTruncated).
	ReadyInOwner(ctx context.Context, q OwnerReadyQuery) ([]Issue, error)
}

var _ OwnerReader = (*GitHub)(nil)

// ownerSearchLimit is the most issues one search reads: GitHub's search returns at most 1000 results.
const ownerSearchLimit = 1000

// restSearchPage is one page of `gh api --paginate search/issues?...`.
type restSearchPage struct {
	TotalCount int              `json:"total_count"`
	Incomplete bool             `json:"incomplete_results"` // GitHub's search timed out
	Items      []restSearchItem `json:"items"`
}

// restSearchItem is one issue in a REST search/issues page.
type restSearchItem struct {
	Number        int    `json:"number"`
	Title         string `json:"title"`
	Body          string `json:"body"`
	URL           string `json:"html_url"`
	RepositoryURL string `json:"repository_url"`
	State         string `json:"state"`
	Labels        []struct {
		Name string `json:"name"`
	} `json:"labels"`
	Assignees []struct {
		Login string `json:"login"`
	} `json:"assignees"`
	PullRequest    *json.RawMessage `json:"pull_request"`
	ParentIssueURL string           `json:"parent_issue_url"`
	User           restUser         `json:"user"`
	CreatedAt      time.Time        `json:"created_at"`
	UpdatedAt      time.Time        `json:"updated_at"`
	SubIssues      struct {
		Total int `json:"total"`
	} `json:"sub_issues_summary"`
	Dependencies struct {
		BlockedBy int `json:"blocked_by"`
	} `json:"issue_dependencies_summary"`
}

// issue converts l into an Issue of repo; closed items get State Closed.
func (l restSearchItem) issue(repo string) Issue {
	is := Issue{Ref: Ref{Repo: repo, N: l.Number}, Title: l.Title, Body: l.Body, URL: l.URL, State: Open}
	if strings.EqualFold(l.State, "closed") {
		is.State = Closed
	}
	if p, ok := refFromAPIURL(l.ParentIssueURL); ok {
		is.Parent = p
	}
	for _, lb := range l.Labels {
		is.Labels = append(is.Labels, lb.Name)
	}
	for _, a := range l.Assignees {
		is.Assignees = append(is.Assignees, a.Login)
	}
	return is
}

// ReadyInOwner runs one paginated REST search (`gh api --paginate search/issues?...`), which
// stays on the ETag cache's path (`internal/ghcache`) and returns each issue's direct sub-issue
// parent (`parent_issue_url`) and open-blocker count (`issue_dependencies_summary.blocked_by`)
// without extra calls per listed issue. Only open ready issues with an open blocker cost one
// cached REST read of their blockers (blockers).
//
// A single assignee goes to the search (`assignee:`, `@me` for Me); several are applied to the
// results, since the search ANDs its qualifiers, with Me resolved by `gh api user` (not a search,
// so the owner still costs one). Filter.GitHub is the query, narrowed (see narrowed). Results of
// another owner, PRs, or (in a full listing) issues without Label are dropped: a stray `)` in the
// query could add them.
func (g *GitHub) ReadyInOwner(ctx context.Context, q OwnerReadyQuery) ([]Issue, error) {
	if !ValidRepo(q.Owner + "/x") {
		return nil, fmt.Errorf("ready issues: %q is not a GitHub owner", q.Owner)
	}
	changes := !q.Since.IsZero()
	terms := []string{"user:" + q.Owner, "type:issue", "archived:false"}
	if !changes {
		// Any state, labelled or not when changes is set: what closed or lost its label is what
		// the caller needs to see.
		terms = append(terms, "label:"+Label, "state:open")
	}
	var logins []string
	switch f := q.Filter; len(f.Assignees) {
	case 0:
	case 1:
		login := f.Assignees[0]
		if login == Me {
			login = "@me"
		}
		terms = append(terms, "assignee:"+login)
	default:
		logins = slices.Clone(f.Assignees)
		if i := slices.Index(logins, Me); i >= 0 {
			out, err := g.gh(ctx, ofOwner(q.Owner), "api", "user", "--jq", ".login")
			if err != nil {
				return nil, fmt.Errorf("ready issues of %s: %w", q.Owner, err)
			}
			logins[i] = strings.TrimSpace(string(out))
		}
	}
	switch s := strings.TrimSpace(q.Filter.GitHub); {
	case changes:
		terms = append(terms, sinceQuery(s, q.Since))
	case s != "":
		terms = append(terms, narrowed(s))
	}
	rows, total, err := g.search(ctx, q.Owner, strings.Join(terms, " "))
	if err != nil {
		return nil, fmt.Errorf("ready issues of %s: %w", q.Owner, err)
	}
	if capped(rows, total) {
		if changes {
			return nil, fmt.Errorf("ready issues of %s since %s: %d or more, more than one search reads: %w",
				q.Owner, q.Since.UTC().Format(time.RFC3339), ownerSearchLimit, ErrTruncated)
		}
		return nil, fmt.Errorf("ready issues of %s: %d or more, more than one search reads", q.Owner, ownerSearchLimit)
	}
	issues := make([]Issue, 0, len(rows))
	for _, l := range rows {
		if l.PullRequest != nil {
			continue
		}
		repo, ok := repoFromAPIURL(l.RepositoryURL)
		if o, _, _ := strings.Cut(repo, "/"); !ok || !strings.EqualFold(o, q.Owner) {
			continue
		}
		is := l.issue(repo)
		hasReady := slices.ContainsFunc(is.Labels, func(s string) bool { return strings.EqualFold(s, Label) })
		if !changes && (is.State != Open || !hasReady) {
			continue
		}
		if logins != nil && !slices.ContainsFunc(is.Assignees, func(a string) bool {
			return slices.ContainsFunc(logins, func(l string) bool { return strings.EqualFold(a, l) })
		}) {
			continue
		}
		if is.State == Open && hasReady && l.Dependencies.BlockedBy > 0 {
			bs, err := g.blockers(ctx, is.Ref)
			if err != nil {
				return nil, fmt.Errorf("ready issues of %s: %w", q.Owner, err)
			}
			is.BlockedBy = bs
		}
		issues = append(issues, is)
	}
	return issues, nil
}

// capped reports whether a search filled its limit, so it may lack results.
func capped(rows []restSearchItem, total int) bool {
	return len(rows) >= ownerSearchLimit || total >= ownerSearchLimit
}

// ErrIncomplete is a search GitHub gave up on part way.
var ErrIncomplete = errors.New("GitHub's search gave incomplete results")

// decodeSearchPages reads the concatenated JSON objects `gh api --paginate search/issues` prints.
func decodeSearchPages(out []byte) (items []restSearchItem, total int, incomplete bool, err error) {
	pages := 0
	dec := json.NewDecoder(bytes.NewReader(out))
	for {
		var page restSearchPage
		if err := dec.Decode(&page); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			return nil, 0, false, err
		}
		incomplete = incomplete || page.Incomplete
		pages++
		total = max(total, page.TotalCount)
		items = append(items, page.Items...)
	}
	if pages == 0 {
		return nil, 0, false, errors.New("empty reply")
	}
	return items, total, incomplete, nil
}

// apiRepoPath splits a GitHub REST URL `https://api.github.com/repos/<owner>/<repo>[/...]` into
// its `owner/repo` and any remaining path segments.
func apiRepoPath(raw string) (repo string, rest []string, ok bool) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Host != "api.github.com" {
		return "", nil, false
	}
	parts := strings.Split(strings.Trim(u.Path, "/"), "/")
	if len(parts) < 3 || parts[0] != "repos" {
		return "", nil, false
	}
	repo = parts[1] + "/" + parts[2]
	if !ValidRepo(repo) {
		return "", nil, false
	}
	return repo, parts[3:], true
}

func repoFromAPIURL(raw string) (string, bool) {
	repo, rest, ok := apiRepoPath(raw)
	return repo, ok && len(rest) == 0
}

func refFromAPIURL(raw string) (Ref, bool) {
	repo, rest, ok := apiRepoPath(raw)
	if !ok || len(rest) != 2 || rest[0] != "issues" {
		return Ref{}, false
	}
	n, ok := number(rest[1])
	if !ok {
		return Ref{}, false
	}
	return Ref{Repo: repo, N: n}, true
}

// blockers reads the issues that block ref with one REST read, `gh api
// repos/<repo>/issues/<n>/dependencies/blocked_by`, which a ghcache in front of gh makes free
// while nothing changed. shortcut: the first page (30 blockers) only.
func (g *GitHub) blockers(ctx context.Context, ref Ref) ([]Blocker, error) {
	out, err := g.gh(ctx, ref.Repo, "api", "repos/"+ref.Repo+"/issues/"+strconv.Itoa(ref.N)+"/dependencies/blocked_by")
	if err != nil {
		return nil, fmt.Errorf("%s: blockers: %w", ref, err)
	}
	var rows []struct {
		State string `json:"state"`
		URL   string `json:"html_url"`
	}
	if err := json.Unmarshal(out, &rows); err != nil {
		return nil, fmt.Errorf("%s: parse blockers: %w", ref, err)
	}
	var bs []Blocker
	for _, r := range rows {
		b, ok := RefFromURL(r.URL)
		if !ok {
			continue
		}
		st := Open
		if strings.EqualFold(r.State, "closed") {
			st = Closed
		}
		bs = append(bs, Blocker{Ref: b, State: st})
	}
	return bs, nil
}
