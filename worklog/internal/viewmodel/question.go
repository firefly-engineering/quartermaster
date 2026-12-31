package viewmodel

import (
	"cmp"
	"fmt"
	"strconv"
	"strings"

	"github.com/firefly-engineering/quartermaster/worklog/internal/record"
	"github.com/firefly-engineering/quartermaster/worklog/internal/runlog"
)

// The words of the question a run the publisher stopped asks, one form per gate, which Obsidian's `ask`
// formula is made of too. What a form names of the refusal goes between them.
const (
	AskDenyOne  = "This run changed 1 file agents may not change without you: "
	AskDeny     = "This run changed " // the count
	AskDenyMany = " files agents may not change without you: "
	AskOthers   = " and others"

	AskSize      = "This run changed " // the count, then files or lines
	AskSizeLimit = ", more than the "  // the limit
	AskSizeOr    = " it may change without you"

	AskReviewOne  = "1 blocking recommendation of this run's reviewer is open"
	AskReviewMany = " blocking recommendations of this run's reviewer are open" // after the count
	AskUnread     = "This run's changes were not reviewed: "                    // why

	// What the review may pass besides the gate that stopped the run.
	AskOversize   = " It is also larger than it may be without you."
	AskBlocking   = " Blocking recommendations of its reviewer are open too."
	AskUnreviewed = " No reviewer has read its changes."

	// What the choices of a run to review do, after what stopped it.
	AskReviewDoes = " Review opens the whole change: your comments go back to the worker, and with none you are asked once whether to publish it as it is." +
		" Send back starts the worker again with what stopped it as its instruction."

	// What became of the developer's review of a run stopped again since, which its question starts with
	// (Again).
	AskAgainOne    = "This run was reviewed before, with 1 comment. "
	AskAgain       = "This run was reviewed before, with " // the count
	AskAgainMany   = " comments. "
	AskSame        = "Nothing changed since, and "
	AskChanged     = "Its commits changed since, and "
	AskAnswered    = "the comment is answered."
	AskAllAnswered = "every comment is answered."
	AskNoAnswer    = "the comment is not answered."
	AskOneOpen     = "1 comment is not answered."
	AskOpen        = " comments are not answered." // after the count

	// AskReviewDoes of such a run.
	AskAgainDoes = " Review shows the answers to your comments, then what changed since if anything did: new comments go back to the worker," +
		" and with none you are asked once whether to publish it as it is. Send back starts the worker again with what stopped it as its instruction."

	AskHardOr = ". This cannot be published anyway. Send it back?"
	// AskSendBackDoes is what the choice does of a run at a gate nothing passes.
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

// Question is what the stopped run of r asks: what is wrong with it, and what each of its choices
// does. "" for a record with no choice, or one that does not keep what the question needs.
func Question(r *record.Record) string {
	if len(r.Choices()) == 0 || r.Refusal == nil {
		return ""
	}
	if r.ToReview() {
		if s := Stopped(r); s != "" {
			if again := Again(r.Refusal.Reviewed); again != "" {
				return again + " " + s + AskAgainDoes
			}
			return s + AskReviewDoes
		}
		return ""
	}
	for _, h := range HardGates {
		if f := r.Refusal; r.Gate == h.Gate && f.Reason != "" {
			return h.Words + f.Reason + AskHardOr + AskSendBackDoes
		}
	}
	return ""
}

// Again says of a run stopped again that it was reviewed, whether its commits changed since, and how many
// comments have no answer; "" for one that was not reviewed.
func Again(v runlog.Reviewed) string {
	if v.Comments == 0 {
		return ""
	}
	one := v.Comments == 1
	s := AskAgainOne
	if !one {
		s = AskAgain + strconv.Itoa(v.Comments) + AskAgainMany
	}
	if v.Changed {
		s += AskChanged
	} else {
		s += AskSame
	}
	switch {
	case v.Unanswered == 0 && one:
		return s + AskAnswered
	case v.Unanswered == 0:
		return s + AskAllAnswered
	case one:
		return s + AskNoAnswer
	case v.Unanswered == 1:
		return s + AskOneOpen
	}
	return s + strconv.Itoa(v.Unanswered) + AskOpen
}

// Stopped is what stopped r, a run to review before it is published, and what else publishing it would
// pass; "" where its record does not say.
func Stopped(r *record.Record) string {
	f := r.Refusal
	if f == nil {
		return ""
	}
	var s string
	count := strconv.Itoa(f.Count)
	switch {
	case r.Gate == runlog.GateDeny && f.Count == 1:
		s = AskDenyOne + paths(f)
	case r.Gate == runlog.GateDeny && f.Count > 0:
		s = AskDeny + count + AskDenyMany + paths(f)
	case r.Gate == runlog.GateSize && f.Count > 0:
		s = AskSize + count + " " + f.Of + AskSizeLimit + strconv.Itoa(f.Limit) + AskSizeOr
	case r.Gate == runlog.GateReview && f.Count == 1:
		s = AskReviewOne
	case r.Gate == runlog.GateReview && f.Count > 0:
		s = count + AskReviewMany
	case r.Gate == runlog.GateReview && f.Reason != "":
		s = AskUnread + f.Reason
	default:
		return ""
	}
	return s + "." + also(f)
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
