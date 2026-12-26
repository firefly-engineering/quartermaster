package publish

import (
	"fmt"
	"strings"
)

const (
	decisionsStart = "<!-- quartermaster-decisions -->"
	decisionsEnd   = "<!-- /quartermaster-decisions -->"
)

// WithDecisions is a PR's body with a line at its end for each of decisions that changed the run's
// path: a rework skipped, the review loop ended early at round, the run's last. Any other took the path
// the code's default takes, or was overtaken by a later review, and is only on the record.
func WithDecisions(body string, decisions []Decision, round int) string {
	var lines []string
	for _, d := range decisions {
		var what string
		switch {
		case d.Name == WorthReworking && d.Answer == DecidedNo:
			what = "No second agent reworked this change: a model judged that the ticket is not worth another implementation"
		case d.Name == NothingNew && d.Round == round && d.Answer == DecidedYes:
			what = fmt.Sprintf("The review ended at round %d with no further response: a model judged that its recommendations "+
				"only repeat ones answered before", d.Round)
		default:
			continue
		}
		lines = append(lines, fmt.Sprintf("%s (decision `%s`: %s, probability %.2f, by `%s`).", what, d.Name, d.Answer, d.Probability, d.Backend))
	}
	if len(lines) == 0 {
		return body
	}
	return strings.TrimRight(body, "\r\n") + "\n\n" + decisionsStart + "\n" + strings.Join(lines, "\n\n") + "\n" + decisionsEnd + "\n"
}
