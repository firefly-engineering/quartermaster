package automerge

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"time"
)

// GH runs gh with args and returns its standard output. A failing run returns an error that
// names what gh wrote.
type GH = func(ctx context.Context, args ...string) ([]byte, error)

// GitHub reads and merges PRs through gh api.
type GitHub struct {
	run GH
	// Sleep waits d, or until ctx is done: the pacing of merge-async's polling, which tests
	// replace so they run in milliseconds.
	Sleep func(ctx context.Context, d time.Duration) error
	// Poll is the wait between two polls of a merge, and MaxPolls the polls before giving up.
	Poll     time.Duration
	MaxPolls int
}

// NewGitHub is a GitHub over run, polling a merge every 5 seconds for up to 5 minutes.
func NewGitHub(run GH) *GitHub {
	return &GitHub{run: run, Sleep: Sleep, Poll: 5 * time.Second, MaxPolls: 60}
}

// Sleep waits d, or until ctx is done.
func Sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// get runs `gh api [--paginate] endpoint` and decodes every JSON value it prints: a
// paginated call prints one per page.
func (g *GitHub) get(ctx context.Context, endpoint string, paginate bool) ([]json.RawMessage, error) {
	args := []string{"api"}
	if paginate {
		args = append(args, "--paginate")
	}
	out, err := g.run(ctx, append(args, endpoint)...)
	if err != nil {
		return nil, fmt.Errorf("gh api %s: %w", endpoint, err)
	}
	var pages []json.RawMessage
	for dec := json.NewDecoder(bytes.NewReader(out)); ; {
		var raw json.RawMessage
		if err := dec.Decode(&raw); errors.Is(err, io.EOF) {
			return pages, nil
		} else if err != nil {
			return nil, fmt.Errorf("gh api %s: %w", endpoint, err)
		}
		pages = append(pages, raw)
	}
}

// list decodes every page of an array-valued call into one slice.
func list[T any](ctx context.Context, g *GitHub, endpoint string) ([]T, error) {
	pages, err := g.get(ctx, endpoint, true)
	if err != nil {
		return nil, err
	}
	var all []T
	for _, p := range pages {
		var page []T
		if err := json.Unmarshal(p, &page); err != nil {
			return nil, fmt.Errorf("gh api %s: %w", endpoint, err)
		}
		all = append(all, page...)
	}
	return all, nil
}

// one decodes a call's single object.
func one[T any](ctx context.Context, g *GitHub, endpoint string) (v T, err error) {
	pages, err := g.get(ctx, endpoint, false)
	if err != nil {
		return v, err
	}
	if len(pages) != 1 {
		return v, fmt.Errorf("gh api %s: want one JSON value, got %d", endpoint, len(pages))
	}
	if err := json.Unmarshal(pages[0], &v); err != nil {
		return v, fmt.Errorf("gh api %s: %w", endpoint, err)
	}
	return v, nil
}

type label struct {
	Name string `json:"name"`
}

func names(ls []label) []string {
	out := make([]string, len(ls))
	for i, l := range ls {
		out[i] = l.Name
	}
	return out
}

// DefaultBranch is the repo's default branch.
func (g *GitHub) DefaultBranch(ctx context.Context, repo string) (string, error) {
	r, err := one[struct {
		DefaultBranch string `json:"default_branch"`
	}](ctx, g, "repos/"+repo)
	if err == nil && r.DefaultBranch == "" {
		err = errors.New("no default branch")
	}
	return r.DefaultBranch, err
}

// OpenPRs lists the repo's open PRs.
func (g *GitHub) OpenPRs(ctx context.Context, repo string) ([]Open, error) {
	type pull struct {
		Number int     `json:"number"`
		URL    string  `json:"html_url"`
		Draft  bool    `json:"draft"`
		Labels []label `json:"labels"`
		Head   struct {
			Ref  string `json:"ref"`
			SHA  string `json:"sha"`
			Repo *struct {
				FullName string `json:"full_name"`
			} `json:"repo"`
		} `json:"head"`
		Base struct {
			Ref string `json:"ref"`
		} `json:"base"`
	}
	pulls, err := list[pull](ctx, g, "repos/"+repo+"/pulls?state=open&per_page=100")
	if err != nil {
		return nil, err
	}
	out := make([]Open, len(pulls))
	for i, p := range pulls {
		// A head repo that is gone (a deleted fork) is a fork all the same.
		fork := p.Head.Repo == nil || p.Head.Repo.FullName != repo
		out[i] = Open{Number: p.Number, URL: p.URL, Head: p.Head.Ref, Base: p.Base.Ref, HeadSHA: p.Head.SHA,
			Fork: fork, Draft: p.Draft, Labels: names(p.Labels)}
	}
	return out, nil
}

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
		i, err := one[struct {
			Labels []label `json:"labels"`
		}](ctx, g, "repos/"+repo+"/issues/"+strconv.Itoa(issue))
		if err != nil {
			return pr, err
		}
		pr.IssueLabels = names(i.Labels)
	} else {
		pr.IssueUnread = "branch " + o.Head + " names no GitHub issue"
	}
	return pr, nil
}

// checks are the check runs and commit statuses of sha. A check run is green when it has
// completed as success, neutral or skipped; a status context is green when its latest state
// is success. The repo's branch protection is not read: every check counts, not only the
// required ones, which is the stricter reading.
func (g *GitHub) checks(ctx context.Context, repo, sha string) ([]Check, error) {
	pages, err := g.get(ctx, "repos/"+repo+"/commits/"+sha+"/check-runs?per_page=100", true)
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

// Merge merges top and everything beneath it: PUT merge-async on top, which returns
// `{"status":"pending","details":{"uuid":…}}`, then a poll of GET merge-async/<uuid> until its
// status is "merged" (it reads "pending" before). Both shapes were observed on GitHub. The
// failure statuses are not: a status of failed, error, cancelled or conflict, or MaxPolls
// polls with neither, is an error.
func (g *GitHub) Merge(ctx context.Context, repo string, top int) error {
	base := "repos/" + repo + "/pulls/" + strconv.Itoa(top) + "/merge-async"
	out, err := g.run(ctx, "api", "--method", "PUT", base)
	if err != nil {
		return fmt.Errorf("gh api PUT %s: %w", base, err)
	}
	var started struct {
		Details struct {
			UUID string `json:"uuid"`
		} `json:"details"`
	}
	if err := json.Unmarshal(out, &started); err != nil || started.Details.UUID == "" {
		return fmt.Errorf("gh api PUT %s: no details.uuid in %q", base, bytes.TrimSpace(out))
	}
	poll := base + "/" + started.Details.UUID
	for range g.MaxPolls {
		if err := g.Sleep(ctx, g.Poll); err != nil {
			return err
		}
		s, err := one[struct {
			Status string `json:"status"`
		}](ctx, g, poll)
		if err != nil {
			return err
		}
		switch s.Status {
		case "merged":
			return nil
		case "failed", "error", "cancelled", "conflict":
			return fmt.Errorf("merge of #%d: %s", top, s.Status)
		}
	}
	return fmt.Errorf("merge of #%d: still running after %d polls", top, g.MaxPolls)
}

// NativeStack reports whether GET repos/{o}/{r}/stacks lists exactly the PRs numbers, bottom
// to top, as one open native stack. merge-async on the top PR of a chain that is not one would
// merge it into its parent branch, not the default branch.
func (g *GitHub) NativeStack(ctx context.Context, repo string, numbers []int) (bool, error) {
	stacks, err := list[struct {
		Open bool `json:"open"`
		PRs  []struct {
			Number int `json:"number"`
		} `json:"pull_requests"`
	}](ctx, g, "repos/"+repo+"/stacks?per_page=100")
	if err != nil {
		return false, err
	}
	for _, s := range stacks {
		if !s.Open || len(s.PRs) != len(numbers) {
			continue
		}
		same := true
		for i, p := range s.PRs {
			same = same && p.Number == numbers[i]
		}
		if same {
			return true, nil
		}
	}
	return false, nil
}
