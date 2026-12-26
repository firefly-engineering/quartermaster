package publish

import (
	"fmt"
	"strings"
)

// The rework stage (spec §9.2, ADR 0029): a second implementer writes the ticket again from the
// first implementation and the lessons its report gave. Its report gives changes of its own, or
// keeps the first.

// The files in the rework's checkout: the first implementer's lessons, and its changes as a diff.
const (
	LessonsFile   = ReportDir + "/lessons.md"
	FirstDiffFile = ReportDir + "/first.diff"
)

// MaxLessons is the runes of a report's lessons.
const MaxLessons = 4000

// What became of a rework, as the record keeps it; "" while it works.
const (
	ReworkAdopted = "reworked"   // its changes replace the first implementation
	ReworkKept    = "kept-first" // it kept the first implementation
	ReworkRefused = "refused"    // its report was refused, so the first implementation goes on
)

// Rework is a run's rework as its record keeps it.
type Rework struct {
	Outcome string `yaml:"outcome,omitempty"`
	Reason  string `yaml:"reason,omitempty"` // why the first was kept, or the report refused
	// Report is the hash of the first implementation's report, as applied.
	Report string `yaml:"report,omitempty"`
}

// LessonsFormat is what the closing text of a first implementer adds when its run is reworked.
func LessonsFormat() string {
	return fmt.Sprintf(
		"Another agent will implement this ticket again from your work. Add %q to your report: "+
			"\"<plain text, no links, at most %d characters>\", what was harder than you expected and what you would do differently.",
		jsonField[Report]("Lessons"), MaxLessons)
}

// ReworkFormat is what the closing text of a rework adds: how its report keeps the first
// implementation.
func ReworkFormat() string {
	return fmt.Sprintf(
		"If the first implementation is better than what you can write, you may keep it in place of your own: "+
			"an %s report with %q: \"<why, plain text, at most %d characters>\" and no %q. It is then published as it is.",
		ReportInReview, jsonField[Report]("KeepFirst"), MaxReason, jsonField[Report]("Changes"))
}

const (
	reworkStart = "<!-- quartermaster-rework -->"
	reworkEnd   = "<!-- /quartermaster-rework -->"
)

// WithRework is a PR's body with a line saying what a rework did, at its end: nothing for a nil
// rw, or one still at work. private leaves out the reason, which a private task's agent wrote.
func WithRework(body string, rw *Rework, private bool) string {
	if rw == nil {
		return body
	}
	var line string
	switch rw.Outcome {
	case ReworkAdopted:
		line = "A second agent reworked this change from a first implementation and its lessons: this is its result."
	case ReworkKept:
		line = "A second agent was asked to rework this change and kept the first implementation."
		if !private && rw.Reason != "" {
			// Judged as shown, after other words on its line (see section).
			reason, _ := neutralise("x "+rw.Reason, Refs{})
			line += " Its reason: " + strings.TrimPrefix(reason, "x ")
		}
	case ReworkRefused:
		line = "A second agent was asked to rework this change and its report was refused: this is the first implementation."
	default:
		return body
	}
	return strings.TrimRight(body, "\r\n") + "\n\n" + reworkStart + "\n" + line + "\n" + reworkEnd + "\n"
}
