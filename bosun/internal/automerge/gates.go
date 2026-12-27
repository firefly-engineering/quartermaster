// Package automerge is bosun's merge pass (ADR 0016): it finds a project's open PR stacks,
// holds each to the project's policy gates (gates.go, pure functions of what GitHub and the note
// say), and merges the ones that pass, whole, through GitHub's merge-async on the top PR. Its
// GitHub client embeds internal/ghstack's. It writes the "Auto-merged" Part, or with no journal
// section a summary on each PR's record.
package automerge

import (
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/firefly-engineering/quartermaster/bosun/internal/config"
	"github.com/firefly-engineering/quartermaster/internal/glob"
	"github.com/firefly-engineering/quartermaster/internal/tracker"
	"github.com/firefly-engineering/quartermaster/internal/vocab"
)

// Gate names a check a PR must pass.
type Gate string

// The gates, in the order they are evaluated and listed.
const (
	GateDispatched  Gate = "dispatched"      // head branch is one bosun's dispatch made
	GateNativeStack Gate = "native-stack"    // a stack of several PRs is one open GitHub native stack
	GateChecks      Gate = "checks"          // every check green
	GateMergeable   Gate = "mergeable"       // not a draft, no conflicts
	GateDeny        Gate = "deny"            // no changed path matches deny
	GateAllow       Gate = "allow"           // every changed path matches allow, when set
	GateSize        Gate = "size"            // within max_files and max_lines
	GateNoAutomerge Gate = "no-automerge"    // no such label on the PR or its issue
	GateHumanIssue  Gate = "ready-for-human" // not from a ready-for-human issue
)

// Gates lists every gate, in evaluation order.
var Gates = []Gate{GateDispatched, GateNativeStack, GateChecks, GateMergeable, GateDeny, GateAllow, GateSize, GateNoAutomerge, GateHumanIssue}

// LabelNoAutomerge is the label that keeps a PR, or its issue, from being merged. The other
// label the gates read, ready-for-human, is [tracker.LabelHuman].
const LabelNoAutomerge = "no-automerge"

// File is one changed file of a PR.
type File struct {
	Path     string
	Previous string // the path before a rename, "" otherwise
}

// Check is one check on a PR's head: a check run, or a commit status.
type Check struct {
	Name  string
	Green bool
	Why   string // what it is, when not green: "failure", "pending", ...
}

// PR is what the gates need to know of one PR.
type PR struct {
	Number       int
	URL          string
	Head, Base   string
	Fork         bool // the head is in another repository
	Draft        bool
	Labels       []string
	Mergeable    *bool // nil while GitHub has not computed it
	Files        []File
	ChangedFiles int // GitHub's count, to spot a truncated Files
	Lines        int // additions plus deletions
	Checks       []Check
	IssueLabels  []string // labels of the issue Head names
	// IssueUnread is why the issue's labels could not be read, "" when IssueLabels is them: a
	// branch that names no issue, or a Linear issue that could not be read. The label gates
	// fail on it rather than pass blind.
	IssueUnread string
	// NotNative is why the PR is not part of the native stack its position needs, "" when it
	// is, or when it stands alone on the default branch.
	NotNative string
}

// Failure is a gate a PR did not pass, and why.
type Failure struct {
	Gate   Gate
	Reason string
}

// Verdict is one PR's result: the gates it passed and those it failed.
type Verdict struct {
	PR     PR
	Passed []Gate
	Failed []Failure
}

// IssueOf is the issue number a dispatch branch `issue-<N>` names; ok is false for any other
// branch, as a Linear identifier or a batch's item id.
func IssueOf(branch string) (n int, ok bool) {
	rest, found := strings.CutPrefix(branch, vocab.IssueBranchPrefix)
	if !found {
		return 0, false
	}
	n, err := strconv.Atoi(rest)
	return n, err == nil && n > 0
}

// Evaluate runs every gate on pr. branches are the dispatch branches of today's note.
func Evaluate(pol config.AutoMerge, branches map[string]bool, pr PR) Verdict {
	v := Verdict{PR: pr}
	for _, g := range Gates {
		if why := fail(g, pol, branches, pr); why != "" {
			v.Failed = append(v.Failed, Failure{Gate: g, Reason: why})
		} else {
			v.Passed = append(v.Passed, g)
		}
	}
	return v
}

// fail is why pr fails g, "" when it passes.
func fail(g Gate, pol config.AutoMerge, branches map[string]bool, pr PR) string {
	switch g {
	case GateDispatched:
		switch {
		case pr.Fork:
			return "head is in a fork"
		case !branches[pr.Head]:
			return fmt.Sprintf("head branch %s is not one of bosun's dispatches", pr.Head)
		}
	case GateNativeStack:
		return pr.NotNative
	case GateChecks:
		if len(pr.Checks) == 0 {
			return "no checks reported"
		}
		var bad []string
		for _, c := range pr.Checks {
			if !c.Green {
				bad = append(bad, c.Name+" ("+c.Why+")")
			}
		}
		if len(bad) > 0 {
			return "not green: " + strings.Join(bad, ", ")
		}
	case GateMergeable:
		switch {
		case pr.Draft:
			return "draft"
		case pr.Mergeable == nil:
			return "mergeability not computed yet"
		case !*pr.Mergeable:
			return "conflicts"
		}
	case GateDeny:
		if len(pr.Files) != pr.ChangedFiles {
			return fmt.Sprintf("file list incomplete: %d of %d", len(pr.Files), pr.ChangedFiles)
		}
		for _, f := range pr.Files {
			for _, p := range paths(f) {
				if glob.MatchAny(pol.Deny, p) {
					return "changes " + p
				}
			}
		}
	case GateAllow:
		if len(pol.Allow) == 0 {
			return ""
		}
		for _, f := range pr.Files {
			for _, p := range paths(f) {
				if !glob.MatchAny(pol.Allow, p) {
					return p + " is not allowed"
				}
			}
		}
	case GateSize:
		switch {
		case pr.ChangedFiles > pol.MaxFiles:
			return fmt.Sprintf("%d files, over max_files %d", pr.ChangedFiles, pol.MaxFiles)
		case pr.Lines > pol.MaxLines:
			return fmt.Sprintf("%d lines, over max_lines %d", pr.Lines, pol.MaxLines)
		}
	case GateNoAutomerge:
		if pr.IssueUnread != "" {
			return "its issue could not be checked: " + pr.IssueUnread
		}
		if slices.Contains(pr.Labels, LabelNoAutomerge) {
			return "the PR has the label"
		}
		if slices.Contains(pr.IssueLabels, LabelNoAutomerge) {
			return "its issue has the label"
		}
	case GateHumanIssue:
		if pr.IssueUnread != "" {
			return "its issue could not be checked: " + pr.IssueUnread
		}
		if slices.Contains(pr.IssueLabels, tracker.LabelHuman) {
			return "its issue is ready-for-human"
		}
	}
	return ""
}

// paths are the paths a changed file touches: both ends of a rename.
func paths(f File) []string {
	if f.Previous != "" {
		return []string{f.Path, f.Previous}
	}
	return []string{f.Path}
}

// Qualifies reports whether every PR of a stack passed every gate: one failing PR holds the
// whole stack.
func Qualifies(vs []Verdict) bool {
	return len(vs) > 0 && !slices.ContainsFunc(vs, func(v Verdict) bool { return len(v.Failed) > 0 })
}

// Held describes why a stack is held, one failure per element, "#N gate: reason".
func Held(vs []Verdict) []string {
	var out []string
	for _, v := range vs {
		for _, f := range v.Failed {
			out = append(out, fmt.Sprintf("#%d %s: %s", v.PR.Number, f.Gate, f.Reason))
		}
	}
	return out
}
