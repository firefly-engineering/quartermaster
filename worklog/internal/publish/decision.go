package publish

import (
	"fmt"
	"strings"

	"github.com/firefly-engineering/quartermaster/internal/decision"
)

// The decisions of a run (ADR 0030, spec §9.2), by the name its record and the config know each by.
const (
	WorthReworking = "worth_reworking" // is this ticket worth a second implementation?
	NothingNew     = "nothing_new"     // does this review only repeat what was answered?
)

// The answers of a decision, its options' ids.
const (
	DecidedYes = "yes"
	DecidedNo  = "no"
)

// Decision is one decision a run asked, as its record keeps it. It holds the decision's fixed words
// and numbers alone: no text of what was judged.
type Decision struct {
	Name        string         `yaml:"name"`
	Round       int            `yaml:"round,omitempty"` // the review round it was about, 0 for none
	Question    string         `yaml:"question"`
	Answer      string         `yaml:"answer,omitempty"` // "" for no answer, on which the code's default applies
	Probability float64        `yaml:"probability,omitempty"`
	Cause       decision.Cause `yaml:"cause,omitempty"`  // why there is no answer
	Reason      string         `yaml:"reason,omitempty"` // the same in a line (decision.Answer.Reason)
	Backend     string         `yaml:"backend"`
}

// Same reports whether o is of the same decision, about the same round.
func (d Decision) Same(o Decision) bool { return d.Name == o.Name && d.Round == o.Round }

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
