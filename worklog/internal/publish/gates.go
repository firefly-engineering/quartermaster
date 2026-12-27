// Package publish is the pure half of the publisher (spec §9.2, ADR 0025): the gates ([Check]:
// bookmarks, branch, deny, size, and review for a run with a review stage) over facts package run
// reads, judged from the run's fork point with trunk, before anything is signed or pushed. It
// reads facts, never a repository: the run package gathers them from jj, git and gh as data, and
// runs nothing of the worker's.
//
// File roles: next.go is the one rule of what a run does next ([Next]: rework, review, wait,
// respond, send back, refuse or publish, ADR 0029; [Run.WillRework], which dispatch asks too); report.go and
// recommendations.go hold the worker report and reviewer recommendations parsers and prompt
// formats ([ParseReport], [ReportFormat], [ParseRecommendations], [RecommendationsFormat],
// [PlainText]); rounds.go manages the rounds of review and response ([ResponseDue],
// [FinalReview], [ApplyResponses], [WithRecommendations]); decision.go formats a run's decisions
// and their line in the PR body; the PR title and body are made from the worker's report with
// goldmark (mentions and other issues' closing keywords neutralised, raw HTML escaped; [Refs]
// lists the issues a run may close), and [Message] sanitises a commit's message (plain text:
// closing keywords for other issues, mentions of logins not allowed and co-authors not configured
// removed, the rest kept verbatim; [Keep] says what it may hold).
package publish

import (
	"fmt"
	"slices"
	"strings"
	"unicode"

	"github.com/firefly-engineering/quartermaster/internal/glob"
	"github.com/firefly-engineering/quartermaster/worklog/internal/config"
	"github.com/firefly-engineering/quartermaster/worklog/internal/runlog"
)

// The gates, in the order Check evaluates them.
const (
	GateBookmarks = runlog.GateBookmarks
	GateBranch    = runlog.GateBranch
	GateDeny      = runlog.GateDeny
	GateSize      = runlog.GateSize
	GateReview    = runlog.GateReview // only when the run has a review stage
)

// ForceGates are the gates `worklog publish --force` passes, [runlog]'s.
var ForceGates = runlog.ForceGates

// FaultReason starts the review gate's refusal of a run whose reviewer left a file that failed a
// check; what is wrong with it follows.
const FaultReason = "the reviewer's recommendations "

// BlockingReason starts the review gate's refusal of a run with a blocking recommendation; the
// blocking items follow.
const BlockingReason = "the reviewer's blocking recommendations: "

// OwedReason starts the review gate's refusal of a run that was at its review, or answering one, when
// its project lost the review stage, its record not saying it was claimed with one (`review_owed`); what
// is missing follows.
const OwedReason = "its project has no review stage any more, and "

// AwaitingReview is what a run says while it waits on a reviewer's recommendations, and the review
// gate's reason when a force passes it with none.
const AwaitingReview = "awaiting the reviewer's recommendations"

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
	Paths []runlog.ChangedPath // every path the changes touch, from the fork point to the top
	Lines int                  // the lines they add and remove
	// Commits are the reported changes' commits, bottom first: the ones recommendations must name.
	Commits []string
	// Recommendations are the reviewer's, nil when it wrote none. ReviewFault is why its file
	// failed a check, "" when it passed or there is none. ReviewerStopped is why this report's
	// reviewer stopped without valid recommendations for Commits, "" while it works or before one
	// ran. Read only when the policy asks for a review.
	Recommendations *Recommendations
	ReviewFault     string
	ReviewerStopped string
	// Conflicts are the commits of the changes that would be conflicted on trunk's head, none when
	// they move there cleanly. Read only when Run.ConflictsMatter.
	Conflicts []Conflict
}

// Policy is how the gates judge: the project's publish config, whether the run has a review
// stage, the branches the record's run published before, and whether the developer forced it
// past deny, size and review.
type Policy struct {
	config.Publish
	Review    bool
	Published []string
	Force     bool
}

// Refusal is a gate's no, with why.
type Refusal struct{ Gate, Reason string }

func (r *Refusal) Error() string { return r.Gate + ": " + r.Reason }

// Check evaluates the gates in order and returns the first refusal, nil when every gate passes.
// [Next] asks for the review gate only once the review is over, or is forced past.
// Force passes deny, size and review; it never passes bookmarks or branch. When Force passes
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
	for _, r := range []*Refusal{deny(f, p), size(f, p), review(f, p)} {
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
	for _, c := range f.Paths {
		if g, ok := denies(p.Deny, c.Path); ok {
			return &Refusal{Gate: GateDeny, Reason: fmt.Sprintf("%s matches the deny glob %s", c.Path, g)}
		}
	}
	return nil
}

// denies is the first of globs that path matches.
func denies(globs []string, path string) (string, bool) {
	i := slices.IndexFunc(globs, func(g string) bool { return glob.Match(g, path) })
	if i < 0 {
		return "", false
	}
	return globs[i], true
}

// Refused is what the record keeps of refusal r of the run, for the question it asks of the developer:
// r is Next's of f under pub, or that of a gate outside Check, for which run and f may be the zero value.
func (run Run) Refused(r Refusal, f Facts, pub config.Publish) *runlog.Refusal {
	out := &runlog.Refusal{Also: run.also(r.Gate, f, pub)}
	if f.Whole() && len(f.Heads) > 0 {
		out.Base, out.Head = f.Fork, f.Top()
	}
	switch r.Gate {
	case GateDeny:
		for _, c := range f.Paths {
			if _, ok := denies(pub.Deny, c.Path); !ok {
				continue
			}
			if out.Count++; out.Count <= runlog.MaxRefusedPaths {
				c.Path = strings.ToValidUTF8(c.Path, "\uFFFD") // the record is YAML
				c.Shown = shownPath(c.Path)
				out.Paths = append(out.Paths, c)
			}
		}
	case GateSize:
		if out.Count, out.Limit, out.Of = len(f.Paths), pub.MaxFiles, runlog.OfFiles; out.Limit <= 0 || out.Count <= out.Limit {
			out.Count, out.Limit, out.Of = f.Lines, pub.MaxLines, runlog.OfLines
		}
	case GateReview:
		out.Count = run.blocked(f)
	}
	if out.Count == 0 {
		out.Reason = strings.TrimRight(PlainText(r.Reason), ".")
	}
	return out
}

// maxShownPath is the most characters of a path that a question shows.
const maxShownPath = 80

// unquotable are what would end the quotes of a shown path, or make a link or HTML of it.
var unquotable = strings.NewReplacer(`"`, "'", "[[", "\uFFFD", "]]", "\uFFFD", "<", "\uFFFD", "`", "\uFFFD")

// plain reports whether c needs no quotes in a shown path.
func plain(c rune) bool {
	return 'a' <= c && c <= 'z' || 'A' <= c && c <= 'Z' || '0' <= c && c <= '9' || strings.ContainsRune("._-/+@", c)
}

// shownPath is runlog.ChangedPath.Shown of path, a name the run's agent chose: "" for a short one of
// ASCII letters, digits and ._-/+@ alone. Any other is in quotes, so that none of it reads as the
// question's own words, with what is not printable replaced and its middle cut out.
func shownPath(path string) string {
	r := []rune(path)
	if len(r) <= maxShownPath && !strings.ContainsFunc(path, func(c rune) bool { return !plain(c) }) {
		return ""
	}
	if len(r) > maxShownPath {
		half := maxShownPath / 2
		r = slices.Concat(r[:half], []rune("…"), r[len(r)-half+1:])
	}
	for i, c := range r {
		if !unicode.IsPrint(c) { // line separators too, which Printable keeps
			r[i] = unicode.ReplacementChar
		}
	}
	return `"` + unquotable.Replace(string(r)) + `"`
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

// review is the last gate, when the run has a review stage: the reviewer read exactly the
// reported commits and none of its recommendations is blocking. Recommendations on other commits
// are ignored, so a later report needs its own.
func review(f Facts, p Policy) *Refusal {
	if !p.Review {
		return nil
	}
	switch {
	case f.awaitsReview():
		return &Refusal{Gate: GateReview, Reason: AwaitingReview}
	case f.ReviewFault != "":
		return &Refusal{Gate: GateReview, Reason: FaultReason + f.ReviewFault}
	case !f.Reviewed():
		return &Refusal{Gate: GateReview, Reason: ReviewerStoppedReason + f.ReviewerStopped}
	}
	var blocking []string
	for _, r := range f.Recommendations.Blocking() {
		blocking = append(blocking, r.String())
	}
	if len(blocking) > 0 {
		return &Refusal{Gate: GateReview, Reason: BlockingReason + strings.Join(blocking, "; ")}
	}
	return nil
}

// Reviewed reports whether the recommendations read are on the reported commits.
func (f Facts) Reviewed() bool {
	return f.Recommendations != nil && sameSet(f.Recommendations.Commits, f.Commits)
}

// awaitsReview reports whether no reviewer has read these commits yet, or one still does: there is
// nothing for the review gate to judge.
func (f Facts) awaitsReview() bool {
	return f.reviewerGaveNone() && f.ReviewerStopped == ""
}

// reviewerGaveNone reports whether there is no review of these commits, a faulty one included.
func (f Facts) reviewerGaveNone() bool { return !f.Reviewed() && f.ReviewFault == "" }

// Whole reports whether the run has every reported change, on a history it shares with trunk.
func (f Facts) Whole() bool {
	return f.Fork != "" && !slices.ContainsFunc(f.Heads, func(h Head) bool { return h.Commit == "" })
}

// Top is the commit of the top change, "" with none.
func (f Facts) Top() string {
	if len(f.Heads) == 0 {
		return ""
	}
	return f.Heads[len(f.Heads)-1].Commit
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
