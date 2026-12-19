package tracker

import (
	"context"
	"encoding/json"
	"fmt"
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
	// its Ref.Repo, in the search's order. Issues of archived repos are not listed. A result the
	// search cannot complete (it fills its limit) is an error, wrapping ErrTruncated for a
	// changes listing (q.Since set).
	ReadyInOwner(ctx context.Context, q OwnerReadyQuery) ([]Issue, error)
}

var _ OwnerReader = (*GitHub)(nil)

// ownerSearchLimit is the most issues one search reads: GitHub's search returns at most 1000 results.
const ownerSearchLimit = 1000

// searched is one element of `gh search issues --json`.
type searched struct {
	listed
	Repository struct {
		NameWithOwner string `json:"nameWithOwner"`
	} `json:"repository"`
}

// ReadyInOwner runs one `gh search issues --owner`, which pages as far as its limit. A single
// assignee goes to the search (`--assignee`, `@me` for Me); several are applied to the results,
// since the search ANDs its qualifiers, with Me resolved by `gh api user` (not a search, so the
// owner still costs one). Filter.GitHub is the query, narrowed (see narrowed). Results of another
// owner, or without Label, are dropped: a stray `)` in the query could add them.
func (g *GitHub) ReadyInOwner(ctx context.Context, q OwnerReadyQuery) ([]Issue, error) {
	if !ValidRepo(q.Owner + "/x") {
		return nil, fmt.Errorf("ready issues: %q is not a GitHub owner", q.Owner)
	}
	changes := !q.Since.IsZero()
	args := []string{"search", "issues", "--owner", q.Owner, "--label", Label, "--state", "open",
		"--archived=false", "--limit", strconv.Itoa(ownerSearchLimit),
		"--json", "number,title,body,url,labels,assignees,repository"}
	if changes {
		// Any state, labelled or not: what closed or lost its label is what the caller needs to see.
		args = []string{"search", "issues", "--owner", q.Owner,
			"--archived=false", "--limit", strconv.Itoa(ownerSearchLimit),
			"--json", "number,title,body,url,labels,assignees,repository,state"}
	}
	var logins []string
	switch f := q.Filter; len(f.Assignees) {
	case 0:
	case 1:
		login := f.Assignees[0]
		if login == Me {
			login = "@me"
		}
		args = append(args, "--assignee", login)
	default:
		logins = slices.Clone(f.Assignees)
		if i := slices.Index(logins, Me); i >= 0 {
			out, err := g.gh(ctx, "api", "user", "--jq", ".login")
			if err != nil {
				return nil, fmt.Errorf("ready issues of %s: %w", q.Owner, err)
			}
			logins[i] = strings.TrimSpace(string(out))
		}
	}
	switch s := strings.TrimSpace(q.Filter.GitHub); {
	case changes:
		args = append(args, sinceQuery(s, q.Since))
	case s != "":
		args = append(args, narrowed(s))
	}
	out, err := g.gh(ctx, args...)
	if err != nil {
		return nil, fmt.Errorf("ready issues of %s: %w", q.Owner, err)
	}
	var rows []searched
	if err := json.Unmarshal(out, &rows); err != nil {
		return nil, fmt.Errorf("ready issues of %s: parse gh's answer: %w", q.Owner, err)
	}
	if len(rows) >= ownerSearchLimit {
		if changes {
			return nil, fmt.Errorf("ready issues of %s since %s: %d or more, more than one search reads: %w",
				q.Owner, q.Since.UTC().Format(time.RFC3339), ownerSearchLimit, ErrTruncated)
		}
		return nil, fmt.Errorf("ready issues of %s: %d or more, more than one search reads", q.Owner, ownerSearchLimit)
	}
	blocked, err := g.blockedInOwner(ctx, q.Owner)
	if err != nil {
		return nil, err
	}
	issues := make([]Issue, 0, len(rows))
	for _, l := range rows {
		repo := l.Repository.NameWithOwner
		if o, _, _ := strings.Cut(repo, "/"); !ValidRepo(repo) || !strings.EqualFold(o, q.Owner) {
			continue
		}
		is := Issue{Ref: Ref{Repo: repo, N: l.Number}, Title: l.Title, Body: l.Body, URL: l.URL, State: Open}
		if changes && strings.EqualFold(l.State, "CLOSED") {
			is.State = Closed
		}
		for _, lb := range l.Labels {
			is.Labels = append(is.Labels, lb.Name)
		}
		for _, a := range l.Assignees {
			is.Assignees = append(is.Assignees, a.Login)
		}
		if !changes && !slices.ContainsFunc(is.Labels, func(s string) bool { return strings.EqualFold(s, Label) }) {
			continue
		}
		if logins != nil && !slices.ContainsFunc(is.Assignees, func(a string) bool {
			return slices.ContainsFunc(logins, func(l string) bool { return strings.EqualFold(a, l) })
		}) {
			continue
		}
		if blocked[strings.ToLower(repo)+"#"+strconv.Itoa(l.Number)] {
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

// blockedInOwner is the owner's open ready issues that have an open blocker, as `repo#N`
// lowercased: one more search, `is:blocked`. `gh search issues` has no blockedBy field to ask for
// the blockers with the rows, and `-is:blocked` would drop a blocked issue from the listing, so
// that the issue could not be picked when its blocker closes (that close may not bump the issue's
// update time, which a changes listing reads); the search only says which issues to read the
// blockers of (blockers).
func (g *GitHub) blockedInOwner(ctx context.Context, owner string) (map[string]bool, error) {
	out, err := g.gh(ctx, "search", "issues", "--owner", owner, "--label", Label, "--state", "open",
		"--archived=false", "--limit", strconv.Itoa(ownerSearchLimit), "--json", "number,repository", "is:blocked")
	if err != nil {
		return nil, fmt.Errorf("ready issues of %s: blocked: %w", owner, err)
	}
	var rows []searched
	if err := json.Unmarshal(out, &rows); err != nil {
		return nil, fmt.Errorf("ready issues of %s: parse gh's answer for blocked issues: %w", owner, err)
	}
	blocked := make(map[string]bool, len(rows))
	for _, r := range rows {
		blocked[strings.ToLower(r.Repository.NameWithOwner)+"#"+strconv.Itoa(r.Number)] = true
	}
	return blocked, nil
}

// blockers reads the issues that block ref with one REST read, `gh api
// repos/<repo>/issues/<n>/dependencies/blocked_by`, which a ghcache in front of gh makes free
// while nothing changed. shortcut: the first page (30 blockers) only.
func (g *GitHub) blockers(ctx context.Context, ref Ref) ([]Blocker, error) {
	out, err := g.gh(ctx, "api", "repos/"+ref.Repo+"/issues/"+strconv.Itoa(ref.N)+"/dependencies/blocked_by")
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
