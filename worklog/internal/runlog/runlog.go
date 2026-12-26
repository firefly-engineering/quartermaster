// Package runlog is what a sandboxed run keeps on its record beside its phase and stage (spec
// §4.5): the recommendations its reviewers made, its rework and the decisions it asked. They are
// types and names, with what follows from those alone, so that the record can hold them and the
// publisher (package publish) judge them, neither knowing the other.
package runlog

import (
	"slices"
	"strconv"

	"github.com/firefly-engineering/quartermaster/internal/decision"
	"github.com/firefly-engineering/quartermaster/internal/vocab"
)

// Progress is what of a run's record decides what the run does next (publish.Next), its phase and
// stage included.
type Progress struct {
	Batch           bool // it is a batch's
	Phase           vocab.Phase
	Stage           vocab.Stage
	Rework          *Rework
	Spare           bool     // it has the other checkout a rework leaves
	Branches        []string // published before
	Round           int      // the reviewers it was given
	Recommendations []ReviewItem
}

// Class is how much a recommendation weighs.
type Class string

// The classes: a blocking recommendation stops the run, advice is only listed.
const (
	Blocking Class = "blocking"
	Advice   Class = "advice"
)

// Recommendation is one thing the reviewer asks of a run's changes.
type Recommendation struct {
	Class Class  `json:"class"`
	File  string `json:"file"` // slash-separated, relative to the checkout's root
	Line  int    `json:"line"` // from 1
	Text  string `json:"text"` // plain text, its links removed, after publish.ParseRecommendations
}

// String is r on one line, `file:line: text`.
func (r Recommendation) String() string {
	return r.File + ":" + strconv.Itoa(r.Line) + ": " + r.Text
}

// Answer is what an implementer did with a recommendation.
type Answer string

// The answers: the code was changed, or it was not, for a reason.
const (
	AnswerDone     Answer = "done"
	AnswerDeclined Answer = "declined"
)

// ReviewItem is a recommendation as the record keeps it: the round of the review that made it,
// and what was done with it, "" when nothing was.
type ReviewItem struct {
	Round          int `yaml:"round"`
	Recommendation `yaml:",inline"`
	Answer         Answer `yaml:"answer,omitempty"`
	Reason         string `yaml:"reason,omitempty"`
}

// OpenBlocking reports whether i, of a run whose last review is of round, is what refuses it: a
// blocking item of that review, which nothing answered.
func (i ReviewItem) OpenBlocking(round int) bool {
	return i.Round == round && i.Class == Blocking && i.Answer == ""
}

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

// The gates a refused run may be published past, whose names its record keeps.
const (
	GateDeny   = "deny"
	GateSize   = "size"
	GateReview = "review" // judges the recommendations, only when the run has a review stage
)

// ForceGates are the gates `worklog publish --force` passes.
var ForceGates = []string{GateDeny, GateSize, GateReview}

// Forceable reports whether --force passes gate.
func Forceable(gate string) bool { return slices.Contains(ForceGates, gate) }

// ReviewerStoppedReason starts the review gate's refusal of a run whose reviewer stopped; why it
// stopped follows.
const ReviewerStoppedReason = "the reviewer stopped with no recommendations for these commits: "
