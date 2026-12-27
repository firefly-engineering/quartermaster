// Package resolve picks the repo a Linear issue belongs to (ADR 0013, docs/bosun.md): by note
// section, `repo:` label, or sole candidate, the pure steps of the resolution order. The agent
// triage and the human question that follow when it fails belong to bosun's dispatch pass.
package resolve

import (
	"slices"
	"strings"

	"github.com/firefly-engineering/quartermaster/bosun/internal/config"
	"github.com/firefly-engineering/quartermaster/internal/tracker"
)

// LabelPrefix starts the label that names an issue's repo: `repo:<repo>`, or
// `repo:<owner>/<repo>`.
const LabelPrefix = "repo:"

// Result is Resolve's answer: Repo is the resolved owner/repo, or "" when unresolved, and then
// Candidates are the repos the issue could belong to, sorted. Candidates is set either way.
type Result struct {
	Repo       string
	Candidates []string
}

// Resolved reports whether a repo was picked.
func (r Result) Resolved() bool { return r.Repo != "" }

// Issue is what Resolve reads of a Linear issue. tracker.Issue carries no Linear project, so
// the caller supplies it: "" when unknown, which resolves by team alone.
type Issue struct {
	tracker.Issue
	LinearProject string
}

// Resolve picks the repo of a Linear issue, in order:
//
//  1. sectionRepo, the repo of the note section holding the issue, when not "";
//  2. a `repo:` label naming one candidate: by repo name, or by owner/repo when two candidates
//     share a repo name;
//  3. the only candidate.
//
// A candidate is a project whose linear.team is the issue's workspace/team, and whose
// linear.project, when set, equals the issue's project, unless that is unknown. A label naming
// a non-candidate, an ambiguous bare name, or labels naming different candidates are ignored,
// not errors: the issue then resolves on its own or stays unresolved.
func Resolve(issue Issue, sectionRepo string, cfg config.Config) Result {
	cands := candidates(issue, cfg)
	if sectionRepo != "" {
		return Result{Repo: sectionRepo, Candidates: cands}
	}
	if repo, ok := fromLabels(issue.Labels, cands); ok {
		return Result{Repo: repo, Candidates: cands}
	}
	if len(cands) == 1 {
		return Result{Repo: cands[0], Candidates: cands}
	}
	return Result{Candidates: cands}
}

func candidates(issue Issue, cfg config.Config) []string {
	team := issue.Ref.Workspace + "/" + issue.Ref.Team
	var out []string
	for repo, p := range cfg.Projects {
		l := p.Linear
		if l == nil || l.Team != team {
			continue
		}
		if l.Project != nil && issue.LinearProject != "" && *l.Project != issue.LinearProject {
			continue
		}
		out = append(out, repo)
	}
	slices.Sort(out)
	return out
}

// fromLabels returns the one candidate the labels name, if they name exactly one.
func fromLabels(labels, cands []string) (string, bool) {
	var found []string
	for _, l := range labels {
		name, ok := strings.CutPrefix(l, LabelPrefix)
		if !ok || name == "" {
			continue
		}
		var match []string
		for _, c := range cands {
			if c == name || !strings.Contains(name, "/") && strings.HasSuffix(c, "/"+name) {
				match = append(match, c)
			}
		}
		if len(match) == 1 && !slices.Contains(found, match[0]) {
			found = append(found, match[0])
		}
	}
	if len(found) == 1 {
		return found[0], true
	}
	return "", false
}
