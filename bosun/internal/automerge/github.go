package automerge

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"

	"github.com/firefly-engineering/quartermaster/internal/ghstack"
)

// GH runs gh with args and returns its standard output. A failing run returns an error that
// names what gh wrote.
type GH = ghstack.GH

// GitHub reads and merges PRs through gh api: the API it embeds (the open PRs, a merge and
// whether a chain is a native stack, shared with the worklog's review), and what the gates read.
type GitHub struct {
	*ghstack.API
}

// NewGitHub is a GitHub over run, polling a merge every 5 seconds for up to 5 minutes.
func NewGitHub(run GH) *GitHub { return &GitHub{API: ghstack.New(run)} }

// ByProject gives the GitHub that reads a project, owner/repo, under the identity its work is done under.
// It reads what the dispatch pass asks of a PR.
type ByProject func(repo string) *GitHub

// OpenPRs is GitHub.OpenPRs under repo's identity.
func (by ByProject) OpenPRs(ctx context.Context, repo string) ([]Open, error) {
	return by(repo).OpenPRs(ctx, repo)
}

// Checks is GitHub.Checks under repo's identity.
func (by ByProject) Checks(ctx context.Context, repo, sha string) ([]Check, error) {
	return by(repo).Checks(ctx, repo, sha)
}

// Comments is GitHub.Comments under repo's identity.
func (by ByProject) Comments(ctx context.Context, repo string, n int) ([]Comment, error) {
	return by(repo).Comments(ctx, repo, n)
}

// Mergeable is GitHub.Mergeable under repo's identity.
func (by ByProject) Mergeable(ctx context.Context, repo string, n int) (*bool, error) {
	return by(repo).Mergeable(ctx, repo, n)
}

// Open is an open PR as the pull list reports it, and Stack PRs in merge order.
type (
	Open  = ghstack.Open
	Stack = ghstack.Stack
)

// Stacks chains the open PRs whose bases lead to the default branch (ghstack.Stacks).
func Stacks(prs []Open, def string) ([]Stack, []string) { return ghstack.Stacks(prs, def) }

func list[T any](ctx context.Context, g *GitHub, endpoint string) ([]T, error) {
	return ghstack.List[T](ctx, g.API, endpoint)
}

func one[T any](ctx context.Context, g *GitHub, endpoint string) (T, error) {
	return ghstack.One[T](ctx, g.API, endpoint)
}

type label = ghstack.Label

func names(ls []label) []string { return ghstack.Names(ls) }

// Load reads everything the gates need of o, and of its issue when its head names one.
func (g *GitHub) Load(ctx context.Context, repo string, o Open) (PR, error) {
	pr := PR{Number: o.Number, URL: o.URL, Head: o.Head, Base: o.Base, Fork: o.Fork, Draft: o.Draft, Labels: o.Labels}
	n := "repos/" + repo + "/pulls/" + strconv.Itoa(o.Number)
	d, err := one[struct {
		Mergeable    *bool `json:"mergeable"`
		Draft        bool  `json:"draft"`
		Additions    int   `json:"additions"`
		Deletions    int   `json:"deletions"`
		ChangedFiles int   `json:"changed_files"`
	}](ctx, g, n)
	if err != nil {
		return pr, err
	}
	pr.Mergeable, pr.Draft, pr.Lines, pr.ChangedFiles = d.Mergeable, o.Draft || d.Draft, d.Additions+d.Deletions, d.ChangedFiles

	files, err := list[struct {
		Filename string `json:"filename"`
		Previous string `json:"previous_filename"`
	}](ctx, g, n+"/files?per_page=100")
	if err != nil {
		return pr, err
	}
	for _, f := range files {
		pr.Files = append(pr.Files, File{Path: f.Filename, Previous: f.Previous})
	}

	if pr.Checks, err = g.checks(ctx, repo, o.HeadSHA); err != nil {
		return pr, err
	}
	if issue, ok := IssueOf(o.Head); ok {
		labels, err := g.IssueLabels(ctx, repo, issue)
		if err != nil {
			return pr, err
		}
		pr.IssueLabels = labels
	} else {
		pr.IssueUnread = "branch " + o.Head + " names no GitHub issue"
	}
	return pr, nil
}

// Mergeable reads whether PR n of repo merges into its base: false when it conflicts, nil while
// GitHub has not computed it.
func (g *GitHub) Mergeable(ctx context.Context, repo string, n int) (*bool, error) {
	d, err := one[struct {
		Mergeable *bool `json:"mergeable"`
	}](ctx, g, "repos/"+repo+"/pulls/"+strconv.Itoa(n))
	return d.Mergeable, err
}

// IssueLabels reads the labels of GitHub issue n of repo.
func (g *GitHub) IssueLabels(ctx context.Context, repo string, n int) ([]string, error) {
	i, err := one[struct {
		Labels []label `json:"labels"`
	}](ctx, g, "repos/"+repo+"/issues/"+strconv.Itoa(n))
	if err != nil {
		return nil, err
	}
	return names(i.Labels), nil
}

// checks are the check runs and commit statuses of sha. A check run is green when it has
// completed as success, neutral or skipped; a status context is green when its latest state
// is success. The repo's branch protection is not read: every check counts, not only the
// required ones, which is the stricter reading.
func (g *GitHub) checks(ctx context.Context, repo, sha string) ([]Check, error) {
	pages, err := g.Get(ctx, "repos/"+repo+"/commits/"+sha+"/check-runs?per_page=100", true)
	if err != nil {
		return nil, err
	}
	var out []Check
	for _, p := range pages {
		var page struct {
			CheckRuns []struct {
				Name       string `json:"name"`
				Status     string `json:"status"`
				Conclusion string `json:"conclusion"`
			} `json:"check_runs"`
		}
		if err := json.Unmarshal(p, &page); err != nil {
			return nil, fmt.Errorf("gh api check-runs of %s: %w", sha, err)
		}
		for _, c := range page.CheckRuns {
			why := c.Conclusion
			if c.Status != "completed" {
				why = c.Status
			}
			green := c.Status == "completed" && (c.Conclusion == "success" || c.Conclusion == "neutral" || c.Conclusion == "skipped")
			out = append(out, Check{Name: c.Name, Green: green, Why: why})
		}
	}
	st, err := one[struct {
		Statuses []struct {
			Context string `json:"context"`
			State   string `json:"state"`
		} `json:"statuses"`
	}](ctx, g, "repos/"+repo+"/commits/"+sha+"/status")
	if err != nil {
		return nil, err
	}
	for _, s := range st.Statuses {
		out = append(out, Check{Name: s.Context, Green: s.State == "success", Why: s.State})
	}
	return out, nil
}

// MergeCommit is the merge commit of PR n, "" while it has none.
func (g *GitHub) MergeCommit(ctx context.Context, repo string, n int) (string, error) {
	p, err := one[struct {
		Merged bool   `json:"merged"`
		SHA    string `json:"merge_commit_sha"`
	}](ctx, g, "repos/"+repo+"/pulls/"+strconv.Itoa(n))
	if err != nil {
		return "", err
	}
	if !p.Merged {
		return "", fmt.Errorf("#%d is not merged", n)
	}
	return p.SHA, nil
}
