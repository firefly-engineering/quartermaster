package tracker

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
)

// RepoLister lists the repos an owner has: the seam behind bosun's `projects."<owner>/*"`
// tables, beside Tracker.
type RepoLister interface {
	// ListRepos is the owner's unarchived repos as owner/repo, sorted. An owner GitHub does not
	// know, or a listing that cannot be completed, is an error.
	ListRepos(ctx context.Context, owner string) ([]string, error)
}

var _ RepoLister = (*GitHub)(nil)

// repoListLimit is the most repos one listing reads. gh pages 100 at a time, and its own default
// stops at 30; a listing that fills the limit may be cut short, which ListRepos reports.
const repoListLimit = 1000

// ListRepos lists owner's unarchived repos with `gh repo list`.
func (g *GitHub) ListRepos(ctx context.Context, owner string) ([]string, error) {
	if !ValidRepo(owner + "/x") {
		return nil, fmt.Errorf("list repos: %q is not a GitHub owner", owner)
	}
	out, err := g.gh(ctx, ofOwner(owner), "repo", "list", owner, "--no-archived", "--limit", strconv.Itoa(repoListLimit), "--json", "nameWithOwner")
	if err != nil {
		return nil, fmt.Errorf("list repos of %s: %w", owner, err)
	}
	var rows []struct {
		NameWithOwner string `json:"nameWithOwner"`
	}
	if err := json.Unmarshal(out, &rows); err != nil {
		return nil, fmt.Errorf("list repos of %s: parse gh's answer: %w", owner, err)
	}
	if len(rows) >= repoListLimit {
		return nil, fmt.Errorf("list repos of %s: %d or more repos, more than one listing reads", owner, repoListLimit)
	}
	repos := make([]string, 0, len(rows))
	for _, r := range rows {
		o, _, _ := strings.Cut(r.NameWithOwner, "/")
		if !ValidRepo(r.NameWithOwner) || !strings.EqualFold(o, owner) {
			return nil, fmt.Errorf("list repos of %s: gh gave %q", owner, r.NameWithOwner)
		}
		repos = append(repos, r.NameWithOwner)
	}
	slices.Sort(repos)
	return repos, nil
}
