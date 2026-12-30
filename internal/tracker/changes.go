package tracker

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
)

// ChangesOverlap is how far before a watermark a changes listing reaches, to absorb the skew
// between the caller's clock and the tracker's, and the search index's lag.
const ChangesOverlap = 5 * time.Minute

// ChangeReader reads many GitHub issues and PRs in few calls: which changed, then those alone, in
// batches. GitHub implements it.
type ChangeReader interface {
	// UpdatedInOwner is the refs of the issues and PRs of owner's repos updated at or after
	// since, from one search. More than the search reads is an error wrapping ErrTruncated.
	UpdatedInOwner(ctx context.Context, owner string, since time.Time) ([]Ref, error)
	// Issues reads refs with one query per repo, or several for a repo with many. Each ref has
	// its Issue, or in errs why it could not be read. An Issue has no Body.
	Issues(ctx context.Context, refs []Ref) (issues map[Ref]Issue, errs map[Ref]error)
}

var _ ChangeReader = (*GitHub)(nil)

// UpdatedInOwner runs one paginated REST search. GitHub's search wants `is:issue` or
// `is:pull-request`, so it asks for either.
func (g *GitHub) UpdatedInOwner(ctx context.Context, owner string, since time.Time) ([]Ref, error) {
	if !ValidRepo(owner + "/x") {
		return nil, fmt.Errorf("changes: %q is not a GitHub owner", owner)
	}
	q := "user:" + owner + " (is:issue OR is:pull-request) " + sinceQuery("", since)
	rows, total, err := g.search(ctx, owner, q)
	if err != nil {
		return nil, fmt.Errorf("changes of %s: %w", owner, err)
	}
	if capped(rows, total) {
		return nil, fmt.Errorf("changes of %s: %d or more, more than one search reads: %w", owner, ownerSearchLimit, ErrTruncated)
	}
	var refs []Ref
	for _, l := range rows {
		if repo, ok := repoFromAPIURL(l.RepositoryURL); ok {
			refs = append(refs, Ref{Repo: repo, N: l.Number})
		}
	}
	return refs, nil
}

// search runs one paginated REST search of owner's issues and PRs. A search GitHub gave up on part way
// (`incomplete_results: true` on any page) returns ErrIncomplete.
func (g *GitHub) search(ctx context.Context, owner, query string) (items []restSearchItem, total int, err error) {
	out, err := g.gh(ctx, ofOwner(owner), "api", "--paginate", "search/issues?advanced_search=true&per_page=100&q="+url.QueryEscape(query))
	if err != nil {
		return nil, 0, err
	}
	items, total, incomplete, err := decodeSearchPages(out)
	if err != nil {
		return nil, 0, fmt.Errorf("parse gh's answer: %w", err)
	}
	if incomplete {
		return nil, 0, ErrIncomplete
	}
	return items, total, nil
}

// batchSize is the most issues one GraphQL query of Issues asks for.
const batchSize = 50

// batchFields is what one issue or PR of a batch is read with: what Issue gives, without the
// body. The two states are aliased because their types differ.
const batchFields = `fragment f on IssueOrPullRequest {
  __typename
  ... on Issue {
    title url issueState: state stateReason labels(first: 100) { nodes { name } }
    subIssuesSummary { total }
    ` + closedByFields + `
  }
  ... on PullRequest { title url prState: state labels(first: 100) { nodes { name } } }
}`

type batchNode struct {
	Type          string       `json:"__typename"`
	Title         string       `json:"title"`
	URL           string       `json:"url"`
	IssueState    string       `json:"issueState"`
	PRState       string       `json:"prState"`
	StateReason   string       `json:"stateReason"`
	Labels        labelNodes   `json:"labels"`
	TimelineItems closedEvents `json:"timelineItems"`
	SubIssues     struct {
		Total int `json:"total"`
	} `json:"subIssuesSummary"`
}

// Issues groups refs by repo and reads each group with one GraphQL query, split at batchSize.
// GraphQL fails the whole query for a number or a repo it does not know, so such a group is read
// again one Issue at a time, which says which ref it is.
func (g *GitHub) Issues(ctx context.Context, refs []Ref) (map[Ref]Issue, map[Ref]error) {
	issues, errs := map[Ref]Issue{}, map[Ref]error{}
	byRepo := map[string][]Ref{}
	for _, r := range refs {
		if err := github(r); err != nil {
			errs[r] = err
			continue
		}
		byRepo[strings.ToLower(r.Repo)] = append(byRepo[strings.ToLower(r.Repo)], r)
	}
	repos := make([]string, 0, len(byRepo))
	for repo := range byRepo {
		repos = append(repos, repo)
	}
	slices.Sort(repos)
	for _, repo := range repos {
		for chunk := range slices.Chunk(byRepo[repo], batchSize) {
			got, err := g.batch(ctx, chunk)
			// gh's words for GraphQL's NOT_FOUND.
			if err != nil && strings.Contains(err.Error(), "Could not resolve to") {
				for _, r := range chunk {
					if is, err := g.Issue(ctx, r); err != nil {
						errs[r] = err
					} else {
						issues[r] = is
					}
				}
				continue
			}
			for _, r := range chunk {
				switch is, ok := got[r]; {
				case err != nil:
					errs[r] = err
				case !ok:
					errs[r] = fmt.Errorf("%s is not on GitHub: %w", r, ErrNotFound)
				default:
					issues[r] = is
				}
			}
		}
	}
	return issues, errs
}

// batch reads refs, all of one repo, with one query.
func (g *GitHub) batch(ctx context.Context, refs []Ref) (map[Ref]Issue, error) {
	owner, name, _ := strings.Cut(refs[0].Repo, "/")
	var q strings.Builder
	q.WriteString("query($owner: String!, $name: String!) { repository(owner: $owner, name: $name) {")
	for _, r := range refs {
		n := strconv.Itoa(r.N)
		q.WriteString(" i" + n + ": issueOrPullRequest(number: " + n + ") { ...f }")
	}
	q.WriteString(" } }\n" + batchFields)
	out, err := g.gh(ctx, refs[0].Repo, "api", "graphql", "-f", "query="+q.String(), "-f", "owner="+owner, "-f", "name="+name)
	if err != nil {
		return nil, err
	}
	var reply struct {
		Data struct {
			Repository map[string]*batchNode `json:"repository"`
		} `json:"data"`
	}
	if err := json.Unmarshal(out, &reply); err != nil {
		return nil, fmt.Errorf("gh: %s: %w", refs[0].Repo, err)
	}
	issues := map[Ref]Issue{}
	for _, r := range refs {
		x := reply.Data.Repository["i"+strconv.Itoa(r.N)]
		if x == nil {
			continue
		}
		is := Issue{Ref: r, Title: x.Title, URL: x.URL, PullRequest: x.Type == "PullRequest", SubIssues: x.SubIssues.Total}
		for _, l := range x.Labels.Nodes {
			is.Labels = append(is.Labels, l.Name)
		}
		state := x.IssueState
		if is.PullRequest {
			state = x.PRState
		}
		switch state {
		case "OPEN":
			is.State = Open
		case "CLOSED":
			is.State = Closed
		case "MERGED":
			is.State = Merged
		default:
			return nil, fmt.Errorf("gh: %s is %q", r, state)
		}
		if is.State == Closed && !is.PullRequest {
			is.Reason = Reason(strings.ToLower(x.StateReason))
			is.ClosedBy = x.TimelineItems.closer()
		}
		issues[r] = is
	}
	return issues, nil
}
