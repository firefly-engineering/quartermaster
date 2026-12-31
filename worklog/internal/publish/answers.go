package publish

import (
	"fmt"
	"strings"

	"github.com/firefly-engineering/quartermaster/worklog/internal/runlog"
)

// A run the developer reviewed before it was published goes back to a worker with their comments
// (spec §9.1), whose report answers each one. The record keeps the comments with their answers
// ([runlog.DevReview]) for the next review. The answers are apart from a report's responses, which are a
// reviewer's recommendations' and number other items.

// MaxAnswer is the runes of one answer. How many there are is bounded by MaxReportSize alone: the worker is
// asked for one for each comment.
const MaxAnswer = 1000

// CommentAnswer is a report's answer to one comment of the developer's.
type CommentAnswer struct {
	Comment int    `json:"comment"` // its number, from 1
	Answer  string `json:"answer"`  // plain text with no link, after ParseReport
}

// AnswersFormat describes what a report adds when its run was sent back with comments.
func AnswersFormat() string {
	return fmt.Sprintf(
		"Your report also carries %q: [{%q: <the comment's number above>, %q: \"<plain text, no links, at most %d characters>\"}], "+
			"one for each of my comments, also for one you change nothing for: what you did, why you did not, or the answer to what it asks. "+
			"I read them before I look at the work again.",
		jsonField[Report]("Answers"), jsonField[CommentAnswer]("Comment"), jsonField[CommentAnswer]("Answer"), MaxAnswer)
}

// OpenComments renders numbered comments from an earlier developer review, starting with lead
// before the clause about line numbers. "" when comments is empty.
func OpenComments(lead string, comments []runlog.NumberedComment) string {
	if len(comments) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString(lead + "; a line is where it was in the change then.\n")
	for _, c := range comments {
		at := ""
		if c.At != "" {
			at = c.At + ": "
		}
		fmt.Fprintf(&b, "\n%d. %s%s\n", c.Number, at, strings.TrimSpace(c.Text))
	}
	return b.String()
}

// cleanAnswers cuts a report's answers to plain text. None refuses the report: one that answers nothing
// leaves its comment open, which the developer sees.
func cleanAnswers(list []CommentAnswer) {
	for i := range list {
		list[i].Answer = plainText(list[i].Answer, MaxAnswer)
	}
}

// ApplyAnswers is rv with the answers of a report, nil when they change nothing of it. A comment with none
// stays as it is, and an answer to no comment of rv's is left out: neither holds the run up. Of two to one comment the last counts.
func ApplyAnswers(rv *runlog.DevReview, answers []CommentAnswer) *runlog.DevReview {
	if rv == nil {
		return nil
	}
	out := rv.Clone()
	for _, a := range answers {
		if a.Comment >= 1 && a.Comment <= len(out.Comments) && a.Answer != "" {
			out.Comments[a.Comment-1].Answer = a.Answer
		}
	}
	if out.Equal(rv) {
		return nil
	}
	return out
}
