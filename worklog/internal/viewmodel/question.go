package viewmodel

import (
	"cmp"
	"fmt"
	"strconv"
	"strings"

	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
	"github.com/firefly-engineering/quartermaster/worklog/internal/runlog"
)

// The words of the question a refused run asks, one form per gate, which Obsidian's `ask` formula
// is made of too. What a form names of the refusal goes between them.
const (
	AskDenyOne   = "This run changed 1 file agents may not change without you: "
	AskDeny      = "This run changed " // the count
	AskDenyMany  = " files agents may not change without you: "
	AskOthers    = " and others"
	AskDenyOneOr = ". Publish it as it is, or send it back to be redone without it?"
	AskDenyOr    = ". Publish it as it is, or send it back to be redone without them?"

	AskSize      = "This run changed " // the count, then files or lines
	AskSizeLimit = ", more than the "  // the limit
	AskSizeOr    = " it may change without you. Publish it as it is, or send it back to be made smaller?"

	AskReviewOne  = "1 blocking recommendation of this run's reviewer is open. Publish it and ignore that one, or send it back to have it fixed?"
	AskReviewMany = " blocking recommendations of this run's reviewer are open. Publish it and ignore them, or send it back to have them fixed?" // after the count
	AskUnread     = "This run's changes were not reviewed: "                                                                                     // why
	AskUnreadOr   = ". Publish them unreviewed, or send them back?"

	AskHardOr = ". This cannot be published anyway. Send it back?"

	// What publishing passes besides the gate that refused, after the question.
	AskOversize   = " It is also larger than it may be without you, which publishing ignores."
	AskBlocking   = " Blocking recommendations of its reviewer are open too, and publishing ignores them."
	AskUnreviewed = " Its changes have not been reviewed, and publishing skips the review."

	// What the choices do, after the question.
	AskPublishDoes  = " Publish anyway opens the PR as the worker left it."
	AskSendBackDoes = " Send back starts the worker again with the refusal as its instruction."
)

// HardGate is a gate no force passes, with the words before what is wrong.
type HardGate struct{ Gate, Words string }

// HardGates are those the question is worded for. A run refused at another asks as one from before
// the record kept its refusal does.
var HardGates = []HardGate{
	{runlog.GateBookmarks, "The commits this run reported cannot be published: "},
	{runlog.GateBranch, "A branch this run reported is not its own to push: "},
	{runlog.GateProject, "This run's project cannot be published from: "},
	{runlog.GateFormat, "The project's formatter failed on this run's changes: "},
	{runlog.GateSign, "This run's commits cannot be signed: "},
}

// Question is what the refused run of r asks: what is wrong with it, and what each of its choices
// does. "" for a record with no choice, or one that does not keep what the question needs.
func Question(r *record.Record) string {
	f := r.Refusal
	if f == nil || len(r.Choices()) == 0 {
		return ""
	}
	both := also(f) + AskPublishDoes + AskSendBackDoes
	count := strconv.Itoa(f.Count)
	switch {
	case r.Gate == runlog.GateDeny && f.Count == 1:
		return AskDenyOne + paths(f) + AskDenyOneOr + both
	case r.Gate == runlog.GateDeny && f.Count > 0:
		return AskDeny + count + AskDenyMany + paths(f) + AskDenyOr + both
	case r.Gate == runlog.GateSize && f.Count > 0:
		return AskSize + count + " " + f.Of + AskSizeLimit + strconv.Itoa(f.Limit) + AskSizeOr + both
	case r.Gate == runlog.GateReview && f.Count == 1:
		return AskReviewOne + both
	case r.Gate == runlog.GateReview && f.Count > 0:
		return count + AskReviewMany + both
	case r.Gate == runlog.GateReview && f.Reason != "":
		return AskUnread + f.Reason + AskUnreadOr + both
	}
	for _, h := range HardGates {
		if r.Gate == h.Gate && f.Reason != "" {
			return h.Words + f.Reason + AskHardOr + AskSendBackDoes
		}
	}
	return ""
}

// also says what publishing passes besides the gate that refused.
func also(f *runlog.Refusal) (s string) {
	if f.Oversize {
		s += AskOversize
	}
	if f.Blocking {
		s += AskBlocking
	}
	if f.Unreviewed {
		s += AskUnreviewed
	}
	return s
}

// paths names the files of f with their line counts.
func paths(f *runlog.Refusal) string {
	var out []string
	for _, c := range f.Paths {
		name := cmp.Or(c.Shown, c.Path)
		if c.Binary {
			out = append(out, name+" (binary)")
			continue
		}
		out = append(out, fmt.Sprintf("%s (+%d -%d)", name, c.Added, c.Removed))
	}
	s := strings.Join(out, ", ")
	if f.Count > runlog.MaxRefusedPaths {
		s += AskOthers
	}
	return s
}
