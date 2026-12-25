// Package publish is the pure half of the publisher (spec §9.2, ADR 0025): the gates a sandboxed
// run's reported changes pass before anything is signed or pushed, and the PR text made from the
// worker's report. It reads facts, never a repository: refresh gathers them from jj, git and gh
// as data, and runs nothing of the worker's.
package publish

import (
	"fmt"
	"slices"

	"github.com/firefly-engineering/quartermaster/internal/glob"
	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
)

// The gates, in the order Check evaluates them.
const (
	GateBookmarks = "bookmarks"
	GateBranch    = "branch"
	GateDeny      = "deny"
	GateSize      = "size"
	GateVerdict   = "verdict" // only with the project's publish.review on
)

// The verdicts a reviewer may give.
const (
	Approve = "approve"
	Refuse  = "refuse"
)

// ReviewerStoppedReason starts the verdict gate's refusal of a run whose reviewer stopped; why it
// stopped follows.
const ReviewerStoppedReason = "the reviewer stopped with no verdict for these commits: "

// Verdict is a reviewer's verdict on a run's changes (publish.review), decoded and checked as
// hostile input by ParseVerdict.
type Verdict struct {
	Verdict string   `json:"verdict"` // Approve or Refuse
	Reason  string   `json:"reason"`  // plain text, its links removed
	Commits []string `json:"commits"` // the commits it judged, as full commit ids
}

// Head is one reported change as the project's store has it.
type Head struct {
	Bookmark string // the name the worker reported, which its branch is pushed as
	Commit   string // its commit id; "" when the run has no such bookmark
	// OnBelow is whether the change below it, the fork point for the bottom, is one of its ancestors.
	OnBelow bool
	// Ahead is whether it holds a commit the change below it, or the fork point, does not.
	Ahead bool
}

// Facts is what the gates judge, read from the project's store and its remote.
type Facts struct {
	Trunk string // the default branch's name
	// Fork is the fork point: the newest commit that is an ancestor of both origin's trunk and the
	// bottom change, the base every gate judges from. "" when they share no history.
	Fork   string
	Heads  []Head // bottom of the stack first
	Merges bool   // a merge commit lies between the fork point and the top change
	// Taken are the reported bookmarks that are a branch on the remote already.
	Taken []string
	Paths []string // every path the changes touch, from the fork point to the top
	Lines int      // the lines they add and remove
	// Commits are the reported changes' commits, bottom first: the ones a verdict must name.
	Commits []string
	// Verdict is the reviewer's, nil when it wrote none. VerdictFault is why its file failed a
	// check, "" when it passed or there is none. ReviewerStopped is why this report's reviewer
	// stopped without a valid verdict for Commits, "" while it works or before one ran. Read only
	// when the policy asks for a review.
	Verdict         *Verdict
	VerdictFault    string
	ReviewerStopped string
}

// Policy is how the gates judge: the project's publish config, the branches the record's run
// published before, and whether the developer forced it past deny, size and verdict.
type Policy struct {
	config.Publish
	Published []string
	Force     bool
}

// Refusal is a gate's no, with why. A Pending one is no "no" yet: the verdict gate waits on a
// reviewer's verdict for these commits.
type Refusal struct {
	Gate, Reason string
	Pending      bool
}

func (r *Refusal) Error() string { return r.Gate + ": " + r.Reason }

// Check evaluates the gates in order and returns the first refusal, nil when every gate passes.
// Force passes deny, size and verdict; it never passes bookmarks or branch. When Force passes
// one or more gates that refused, forced holds every such refusal in gate order (nil when none
// refused or when Check itself refuses).
func Check(f Facts, p Policy) (*Refusal, []Refusal) {
	if r := bookmarks(f); r != nil {
		return r, nil
	}
	for _, b := range f.Taken {
		if !slices.Contains(p.Published, b) {
			return &Refusal{Gate: GateBranch, Reason: fmt.Sprintf("branch %q is taken on the remote, and this run did not publish it", b)}, nil
		}
	}
	var refusals []Refusal
	for _, r := range []*Refusal{deny(f, p), size(f, p), verdict(f, p)} {
		if r != nil {
			refusals = append(refusals, *r)
		}
	}
	if !p.Force {
		if len(refusals) > 0 {
			return &refusals[0], nil
		}
		return nil, nil
	}
	return nil, refusals
}

func deny(f Facts, p Policy) *Refusal {
	for _, path := range f.Paths {
		for _, g := range p.Deny {
			if glob.Match(g, path) {
				return &Refusal{Gate: GateDeny, Reason: fmt.Sprintf("%s matches the deny glob %s", path, g)}
			}
		}
	}
	return nil
}

func size(f Facts, p Policy) *Refusal {
	if n := len(f.Paths); p.MaxFiles > 0 && n > p.MaxFiles {
		return &Refusal{Gate: GateSize, Reason: fmt.Sprintf("%d files changed, at most %d", n, p.MaxFiles)}
	}
	if p.MaxLines > 0 && f.Lines > p.MaxLines {
		return &Refusal{Gate: GateSize, Reason: fmt.Sprintf("%d lines changed, at most %d", f.Lines, p.MaxLines)}
	}
	return nil
}

// verdict is the last gate, with the project's review on: the reviewer approved exactly the
// reported commits. A verdict for other commits is ignored, so a later report needs its own.
func verdict(f Facts, p Policy) *Refusal {
	if !p.Review {
		return nil
	}
	v := f.Verdict
	switch {
	case f.VerdictFault != "":
		return &Refusal{Gate: GateVerdict, Reason: "the reviewer's verdict " + f.VerdictFault}
	case v == nil || !sameSet(v.Commits, f.Commits):
		if f.ReviewerStopped != "" {
			return &Refusal{Gate: GateVerdict, Reason: ReviewerStoppedReason + f.ReviewerStopped}
		}
		return &Refusal{Gate: GateVerdict, Reason: "awaiting the reviewer's verdict", Pending: true}
	case v.Verdict != Approve:
		return &Refusal{Gate: GateVerdict, Reason: "the reviewer refused: " + v.Reason}
	}
	return nil
}

// sameSet reports whether a and b hold the same ids, in any order.
func sameSet(a, b []string) bool {
	a, b = slices.Clone(a), slices.Clone(b)
	slices.Sort(a)
	slices.Sort(b)
	return slices.Equal(a, b)
}

// bookmarks is the first gate: every reported bookmark exists, none is trunk, and the changes
// are one line of new commits descending from their fork point with trunk.
func bookmarks(f Facts) *Refusal {
	below := "the fork point"
	for i, h := range f.Heads {
		switch {
		case h.Bookmark == f.Trunk:
			return &Refusal{Gate: GateBookmarks, Reason: fmt.Sprintf("%q is the trunk", h.Bookmark)}
		case h.Commit == "":
			return &Refusal{Gate: GateBookmarks, Reason: fmt.Sprintf("the run has no bookmark %q", h.Bookmark)}
		case i == 0 && f.Fork == "":
			return &Refusal{Gate: GateBookmarks, Reason: fmt.Sprintf("%q has no fork point with trunk: it shares no history with %s", h.Bookmark, f.Trunk)}
		case !h.OnBelow:
			return &Refusal{Gate: GateBookmarks, Reason: fmt.Sprintf("%q does not descend from %s: the changes are not one line", h.Bookmark, below)}
		case !h.Ahead:
			return &Refusal{Gate: GateBookmarks, Reason: fmt.Sprintf("%q adds nothing over %s", h.Bookmark, below)}
		}
		below = fmt.Sprintf("%q", h.Bookmark)
	}
	if f.Merges {
		return &Refusal{Gate: GateBookmarks, Reason: "a merge commit lies between the fork point and the top change: the changes are not one line"}
	}
	return nil
}
