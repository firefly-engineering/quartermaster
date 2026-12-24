package tracker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"time"
)

var _ Triager = (*GitHub)(nil)

type restUser struct {
	Login string `json:"login"`
}

// restTriageItem is one element of `gh api repos/<repo>/issues`.
type restTriageItem struct {
	Number    int       `json:"number"`
	Title     string    `json:"title"`
	URL       string    `json:"html_url"`
	CreatedAt time.Time `json:"created_at"`
	User      restUser  `json:"user"`
	Labels    []struct {
		Name string `json:"name"`
	} `json:"labels"`
	PullRequest *json.RawMessage `json:"pull_request"`
	SubIssues   struct {
		Total int `json:"total"`
	} `json:"sub_issues_summary"`
}

// restComment is one element of `gh api repos/<repo>/issues/<n>/comments`.
type restComment struct {
	User      restUser  `json:"user"`
	Body      string    `json:"body"`
	URL       string    `json:"html_url"`
	CreatedAt time.Time `json:"created_at"`
}

// decodeArrays reads what `gh api --paginate` prints for a REST list: one merged array, or one a
// page.
func decodeArrays[T any](out []byte) ([]T, error) {
	var all []T
	dec := json.NewDecoder(bytes.NewReader(out))
	for {
		var page []T
		if err := dec.Decode(&page); errors.Is(err, io.EOF) {
			return all, nil
		} else if err != nil {
			return nil, err
		}
		all = append(all, page...)
	}
}

// Login reads `gh api user`.
func (g *GitHub) Login(ctx context.Context) (string, error) {
	out, err := g.gh(ctx, "api", "user")
	if err != nil {
		return "", err
	}
	var u restUser
	if err := json.Unmarshal(out, &u); err != nil {
		return "", fmt.Errorf("gh: user: %w", err)
	}
	if u.Login == "" {
		return "", errors.New("gh: user: no login")
	}
	return u.Login, nil
}

// TriageCandidates reads project's open issues with `gh api --paginate repos/<project>/issues`, which
// carries each one's author and sub-issue count, and drops the PRs and the issues past triage. A
// project with issues disabled has none.
func (g *GitHub) TriageCandidates(ctx context.Context, project string) ([]Issue, error) {
	enabled, err := g.hasIssues(ctx, project)
	if err != nil || !enabled {
		return nil, err
	}
	out, err := g.gh(ctx, "api", "--paginate", "repos/"+project+"/issues?state=open&sort=created&direction=asc&per_page=100")
	if err != nil {
		return nil, err
	}
	rows, err := decodeArrays[restTriageItem](out)
	if err != nil {
		return nil, fmt.Errorf("gh: %s: %w", project, err)
	}
	var issues []Issue
	for _, l := range rows {
		if l.PullRequest != nil {
			continue
		}
		is := Issue{Ref: Ref{Repo: project, N: l.Number}, Title: l.Title, URL: l.URL, State: Open,
			Author: l.User.Login, Created: l.CreatedAt, SubIssues: l.SubIssues.Total}
		for _, lb := range l.Labels {
			is.Labels = append(is.Labels, lb.Name)
		}
		if slices.ContainsFunc(is.Labels, func(s string) bool {
			return strings.EqualFold(s, Label) || strings.EqualFold(s, LabelHuman) || strings.EqualFold(s, LabelWontfix)
		}) {
			continue
		}
		issues = append(issues, is)
	}
	return issues, nil
}

// Comments reads `gh api --paginate repos/<repo>/issues/<n>/comments`.
func (g *GitHub) Comments(ctx context.Context, ref Ref) ([]Comment, error) {
	if err := github(ref); err != nil {
		return nil, err
	}
	out, err := g.gh(ctx, "api", "--paginate", "repos/"+ref.Repo+"/issues/"+strconv.Itoa(ref.N)+"/comments?per_page=100")
	if err != nil {
		return nil, err
	}
	rows, err := decodeArrays[restComment](out)
	if err != nil {
		return nil, fmt.Errorf("gh: %s: %w", ref, err)
	}
	var comments []Comment
	for _, c := range rows {
		comments = append(comments, Comment{Author: c.User.Login, Text: c.Body, URL: c.URL, At: c.CreatedAt})
	}
	return comments, nil
}
