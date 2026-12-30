package tracker

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"slices"
	"strings"
)

// LabelFromAgent is the label that marks an issue the publisher filed from a sandboxed worker's
// follow-up, unless `[publish] followup_label` names another. bosun's triage never treats a
// marked issue as the developer's (docs/bosun.md).
const LabelFromAgent = "from-agent"

// NewIssue is an issue to file.
type NewIssue struct {
	Title, Body string
	Labels      []string
	// Marker is a line of Body no other issue carries: an issue of the project that has it is
	// this one, filed already.
	Marker string
}

// Filer opens issues. GitHub implements it.
type Filer interface {
	// File opens is in project, an owner/repo, creating its labels when missing, and returns the
	// issue's URL. When an issue of project carries is.Marker already, it files nothing and
	// returns that one's.
	File(ctx context.Context, project string, is NewIssue) (string, error)
}

var _ Filer = (*GitHub)(nil)

// markerLines is how far down a body File looks for a marker: it is near the top, above any
// text the filer did not write.
const markerLines = 4

type filedIssue struct {
	Body   string `json:"body"`
	URL    string `json:"html_url"`
	Number int    `json:"number"`
	Labels []struct {
		Name string `json:"name"`
	} `json:"labels"`
}

// File files is with `gh api`, every value a raw field (-f), never read from a file.
// shortcut: only the newest 100 issues and PRs are searched for the marker, plenty for a retry;
// page through them if a repository opens more than that between two refreshes.
func (g *GitHub) File(ctx context.Context, project string, is NewIssue) (string, error) {
	out, err := g.gh(ctx, project, "api", "repos/"+project+"/issues?state=all&sort=created&direction=desc&per_page=100")
	if err != nil {
		return "", err
	}
	var have []filedIssue
	if err := json.Unmarshal(out, &have); err != nil {
		return "", fmt.Errorf("gh: %s: %w", project, err)
	}
	for _, h := range have {
		lines := strings.SplitN(h.Body, "\n", markerLines+1)
		lines = lines[:min(len(lines), markerLines)]
		if slices.ContainsFunc(lines, func(l string) bool { return strings.TrimRight(l, "\r") == is.Marker }) {
			return h.URL, g.label(ctx, project, h, is.Labels)
		}
	}
	for _, l := range is.Labels {
		if err := g.ensureLabel(ctx, project, l); err != nil {
			return "", err
		}
	}
	args := []string{"api", "--method", "POST", "repos/" + project + "/issues", "-f", "title=" + is.Title, "-f", "body=" + is.Body}
	for _, l := range is.Labels {
		args = append(args, "-f", "labels[]="+l)
	}
	out, err = g.gh(ctx, project, args...)
	if err != nil {
		return "", err
	}
	var made filedIssue
	if err := json.Unmarshal(out, &made); err != nil || made.URL == "" {
		return "", fmt.Errorf("gh: %s: the new issue has no URL", project)
	}
	// GitHub drops the labels of a new issue silently for a token that may not set them.
	return made.URL, g.label(ctx, project, made, is.Labels)
}

// label adds to the issue those of labels it lacks.
func (g *GitHub) label(ctx context.Context, project string, is filedIssue, labels []string) error {
	args := []string{"api", "--method", "POST", fmt.Sprintf("repos/%s/issues/%d/labels", project, is.Number)}
	n := len(args)
	for _, l := range labels {
		has := false
		for _, h := range is.Labels {
			has = has || strings.EqualFold(h.Name, l)
		}
		if !has {
			args = append(args, "-f", "labels[]="+l)
		}
	}
	if len(args) == n {
		return nil
	}
	_, err := g.gh(ctx, project, args...)
	return err
}

// ensureLabel creates project's label when it is missing.
func (g *GitHub) ensureLabel(ctx context.Context, project, label string) error {
	_, err := g.gh(ctx, project, "api", "repos/"+project+"/labels/"+url.PathEscape(label))
	if err == nil || !strings.Contains(err.Error(), "HTTP 404") {
		return err
	}
	_, err = g.gh(ctx, project, "api", "--method", "POST", "repos/"+project+"/labels", "-f", "name="+label, "-f", "color=ededed")
	return err
}
