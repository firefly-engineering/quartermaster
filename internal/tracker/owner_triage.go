package tracker

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"
)

// OwnerTriager lists an owner's triage candidates across all its repos in one call: Triager's
// TriageCandidates for bosun's `projects."<owner>/*"` tables, and what the worklog's refresh lists
// an owner's configured projects with. GitHub implements it.
type OwnerTriager interface {
	// TriageCandidatesInOwner lists the open issues of the owner's unarchived repos that carry
	// none of Label, LabelHuman and LabelWontfix, each as TriageCandidates gives it. With since
	// set it lists the changes: every issue updated at or after since, in any state and labelled
	// or not, so that ListedForTriage says which are candidates still. A result that fills the
	// search's limit is an error wrapping ErrTruncated; an incomplete one wraps ErrIncomplete.
	TriageCandidatesInOwner(ctx context.Context, owner string, since time.Time) ([]Issue, error)
}

var _ OwnerTriager = (*GitHub)(nil)

// pastTriage are the labels that take an open issue out of the triage candidates.
var pastTriage = []string{Label, LabelHuman, LabelWontfix}

// ListedForTriage reports whether is belongs in a candidate listing: open and carrying none of
// Label, LabelHuman and LabelWontfix. It is wider than NeedsTriage: bosun's triage pass decides
// which of these it starts on.
func ListedForTriage(is Issue) bool {
	return is.State == Open && !is.PullRequest && !slices.ContainsFunc(is.Labels, func(l string) bool {
		return slices.ContainsFunc(pastTriage, func(p string) bool { return strings.EqualFold(l, p) })
	})
}

// TriageCandidatesInOwner runs one paginated REST search.
func (g *GitHub) TriageCandidatesInOwner(ctx context.Context, owner string, since time.Time) ([]Issue, error) {
	if !ValidRepo(owner + "/x") {
		return nil, fmt.Errorf("triage candidates: %q is not a GitHub owner", owner)
	}
	changes := !since.IsZero()
	q := "user:" + owner + " is:issue archived:false"
	if changes {
		q += " " + sinceQuery("", since)
	} else {
		q += " state:open -label:" + strings.Join(pastTriage, " -label:")
	}
	rows, total, err := g.search(ctx, owner, q)
	if err != nil {
		return nil, fmt.Errorf("triage candidates of %s: %w", owner, err)
	}
	if capped(rows, total) {
		return nil, fmt.Errorf("triage candidates of %s: %d or more, more than one search reads: %w", owner, ownerSearchLimit, ErrTruncated)
	}
	var issues []Issue
	for _, l := range rows {
		repo, ok := repoFromAPIURL(l.RepositoryURL)
		if o, _, _ := strings.Cut(repo, "/"); l.PullRequest != nil || !ok || !strings.EqualFold(o, owner) {
			continue
		}
		is := l.issue(repo)
		is.Body, is.Author, is.Created, is.Updated, is.SubIssues = "", l.User.Login, l.CreatedAt, l.UpdatedAt, l.SubIssues.Total
		if changes || ListedForTriage(is) {
			issues = append(issues, is)
		}
	}
	return issues, nil
}
