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
)

// Head is one reported change as the project's store has it.
type Head struct {
	Bookmark string // the name the worker reported, which its branch is pushed as
	Commit   string // its commit id; "" when the run has no such bookmark
	// OnBelow is whether the change below it, trunk for the bottom, is one of its ancestors.
	OnBelow bool
	// Ahead is whether it holds a commit the change below it, or trunk, does not.
	Ahead bool
}

// Facts is what the gates judge, read from the project's store and its remote.
type Facts struct {
	Trunk  string // the default branch's name
	Heads  []Head // bottom of the stack first
	Merges bool   // a merge commit lies between trunk and the top change
	// Taken are the reported bookmarks that are a branch on the remote already.
	Taken []string
	Paths []string // every path the changes touch, from their fork point with trunk to the top
	Lines int      // the lines they add and remove
}

// Policy is how the gates judge: the project's publish config, the branches the record's run
// published before, and whether the developer forced it past deny and size.
type Policy struct {
	config.Publish
	Published []string
	Force     bool
}

// Refusal is a gate's no, with why.
type Refusal struct{ Gate, Reason string }

func (r *Refusal) Error() string { return r.Gate + ": " + r.Reason }

// Check evaluates the gates in order and returns the first refusal, nil when every gate passes.
// Force passes deny and size; it never passes bookmarks or branch.
func Check(f Facts, p Policy) *Refusal {
	if r := bookmarks(f); r != nil {
		return r
	}
	for _, b := range f.Taken {
		if !slices.Contains(p.Published, b) {
			return &Refusal{GateBranch, fmt.Sprintf("branch %q is taken on the remote, and this run did not publish it", b)}
		}
	}
	if p.Force {
		return nil
	}
	for _, path := range f.Paths {
		for _, g := range p.Deny {
			if glob.Match(g, path) {
				return &Refusal{GateDeny, fmt.Sprintf("%s matches the deny glob %s", path, g)}
			}
		}
	}
	if n := len(f.Paths); p.MaxFiles > 0 && n > p.MaxFiles {
		return &Refusal{GateSize, fmt.Sprintf("%d files changed, at most %d", n, p.MaxFiles)}
	}
	if p.MaxLines > 0 && f.Lines > p.MaxLines {
		return &Refusal{GateSize, fmt.Sprintf("%d lines changed, at most %d", f.Lines, p.MaxLines)}
	}
	return nil
}

// bookmarks is the first gate: every reported bookmark exists, none is trunk, and the changes
// are one line of new commits descending from trunk.
func bookmarks(f Facts) *Refusal {
	below := "trunk"
	for _, h := range f.Heads {
		switch {
		case h.Bookmark == f.Trunk:
			return &Refusal{GateBookmarks, fmt.Sprintf("%q is the trunk", h.Bookmark)}
		case h.Commit == "":
			return &Refusal{GateBookmarks, fmt.Sprintf("the run has no bookmark %q", h.Bookmark)}
		case !h.OnBelow:
			return &Refusal{GateBookmarks, fmt.Sprintf("%q does not descend from %s: the changes are not one line", h.Bookmark, below)}
		case !h.Ahead:
			return &Refusal{GateBookmarks, fmt.Sprintf("%q adds nothing over %s", h.Bookmark, below)}
		}
		below = fmt.Sprintf("%q", h.Bookmark)
	}
	if f.Merges {
		return &Refusal{GateBookmarks, "a merge commit lies between trunk and the top change: the changes are not one line"}
	}
	return nil
}
