// Package runlog is what a sandboxed run keeps on its record beside its phase and stage (spec
// §4.5): the recommendations its reviewers made (review items), its rework, the decisions it
// asked, the [Refusal] its question is made of, and [Progress], what of it says what the run does
// next. They are types and names, with what follows from those alone, so that the record can hold
// them and the publisher (package publish) judge them, neither knowing the other.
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
	ConflictRound   int // the times it was sent back to be rebased, as its changes conflicted with trunk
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
	// Heads are the commits of the first implementation's changes when the rework began, bottom first,
	// separated by a space, for a run whose first checkout nothing keeps the second agent from writing in:
	// one on another machine. "" is any other's, and that of a run an agent went on with since.
	Heads string `yaml:"heads,omitempty"`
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

// The gates the publisher refuses a run at, whose names its record keeps. The first three are those
// it may be published past.
const (
	GateDeny      = "deny"
	GateSize      = "size"
	GateReview    = "review" // judges the recommendations, only when the run has a review stage
	GateBookmarks = "bookmarks"
	GateBranch    = "branch"
	GateProject   = "project"
	GateFormat    = "format"
	GateSign      = "sign"
)

// Refusal is what the question a refused run asks needs beside its gate, as the record keeps it.
// Each gate sets its own part.
type Refusal struct {
	// Paths are the files the deny gate refused, at most MaxRefusedPaths of them, and Count all of
	// them. Of the size gate Count is what is over Limit, counted in Of; of the review gate it is the
	// open blocking recommendations.
	Paths []ChangedPath `yaml:"paths,omitempty"`
	Count int           `yaml:"count,omitempty"`
	Limit int           `yaml:"limit,omitempty"`
	Of    string        `yaml:"of,omitempty"` // OfFiles or OfLines
	// Reason is what is wrong, in plain text with no gate's name, where no other field says it.
	Reason string `yaml:"reason,omitempty"`
	// Reviewed is, for a run stopped again since the developer reviewed it, what became of that.
	Reviewed Reviewed `yaml:"reviewed,omitempty"`
	Also     `yaml:",inline"`
	// Base and Head are the commits the refused changes lie between: the run's fork point with trunk,
	// and its top change. "" when it was refused before they were known.
	Base string `yaml:"base,omitempty"`
	Head string `yaml:"head,omitempty"`
}

// Also is what a force past the gate that refused a run would pass besides it, so that the question
// hides none of it. The gate itself is not in it.
type Also struct {
	Oversize   bool `yaml:"oversize,omitempty"`   // the size gate refuses too
	Blocking   bool `yaml:"blocking,omitempty"`   // its reviewer's blocking recommendations are open
	Unreviewed bool `yaml:"unreviewed,omitempty"` // it is to be reviewed, and these changes were not
}

// MaxRefusedPaths is how many files a Refusal names.
const MaxRefusedPaths = 5

// What the size gate counts.
const (
	OfFiles = "files"
	OfLines = "lines"
)

// ChangedPath is a file a run changed, with the lines added and removed, which a binary one has none
// of.
type ChangedPath struct {
	Path string `yaml:"path"`
	// Shown is Path as a question names it, quoted, printable and shortened; "" when Path itself is.
	Shown   string `yaml:"shown,omitempty"`
	Added   int    `yaml:"added"`
	Removed int    `yaml:"removed"`
	Binary  bool   `yaml:"binary,omitempty"`
}

// Clone is a deep copy, nil for nil.
func (r *Refusal) Clone() *Refusal {
	if r == nil {
		return nil
	}
	c := *r
	c.Paths = slices.Clone(r.Paths)
	return &c
}

// Equal reports whether r and o say the same.
func (r *Refusal) Equal(o *Refusal) bool {
	if r == nil || o == nil {
		return r == o
	}
	return slices.Equal(r.Paths, o.Paths) && r.Count == o.Count && r.Limit == o.Limit && r.Of == o.Of &&
		r.Reason == o.Reason && r.Reviewed == o.Reviewed && r.Also == o.Also && r.Base == o.Base && r.Head == o.Head
}

// DevReview is the developer's last review of a run before it was published, one that left comments and
// so sent the run back. It is no approval.
type DevReview struct {
	// Base and Head are the commits the change they read lies between, as Refusal's.
	Base     string       `yaml:"base,omitempty"`
	Head     string       `yaml:"head,omitempty"`
	Comments []DevComment `yaml:"comments"`
}

// DevComment is one comment of a DevReview, numbered by its place in it, from 1.
type DevComment struct {
	At     string `yaml:"at,omitempty"` // where it is, `file:line`; "" for one on the whole change
	Text   string `yaml:"text"`
	Answer string `yaml:"answer,omitempty"` // the worker's, plain text; "" when it gave none
}

// String is c on one line, with its answer, or that it has none.
func (c DevComment) String() string {
	s := c.Text
	if c.At != "" {
		s = c.At + ": " + s
	}
	if c.Answer == "" {
		return s + " [not answered]"
	}
	return s + " [answer: " + c.Answer + "]"
}

// Clone is a deep copy, nil for nil.
func (r *DevReview) Clone() *DevReview {
	if r == nil {
		return nil
	}
	c := *r
	c.Comments = slices.Clone(r.Comments)
	return &c
}

// Equal reports whether r and o say the same.
func (r *DevReview) Equal(o *DevReview) bool {
	if r == nil || o == nil {
		return r == o
	}
	return r.Base == o.Base && r.Head == o.Head && slices.Equal(r.Comments, o.Comments)
}

// NumberedComment is a DevComment with its 1-based number on a DevReview.
type NumberedComment struct {
	Number int
	DevComment
}

// OpenNumbered are the comments with no answer, each with its 1-based number on r; none for nil.
func (r *DevReview) OpenNumbered() (open []NumberedComment) {
	if r == nil {
		return nil
	}
	for i, c := range r.Comments {
		if c.Answer == "" {
			open = append(open, NumberedComment{Number: i + 1, DevComment: c})
		}
	}
	return open
}

// Open are the comments with no answer, none for nil.
func (r *DevReview) Open() (open []DevComment) {
	for _, c := range r.OpenNumbered() {
		open = append(open, c.DevComment)
	}
	return open
}

// Since is what became of r for a run whose top commit is head now.
func (r *DevReview) Since(head string) Reviewed {
	return Reviewed{Comments: len(r.Comments), Changed: head != r.Head, Unanswered: len(r.Open())}
}

// Reviewed is what became of the developer's last review of a run by its next stop. The zero value is no
// review: one that left no comment sent nothing back.
type Reviewed struct {
	Comments   int  `yaml:"comments"`
	Changed    bool `yaml:"changed"` // the run's top commit is another
	Unanswered int  `yaml:"unanswered"`
}

// ForceGates are the gates `worklog publish --force` passes.
var ForceGates = []string{GateDeny, GateSize, GateReview}

// Forceable reports whether --force passes gate.
func Forceable(gate string) bool { return slices.Contains(ForceGates, gate) }

// ReviewerStoppedReason starts the review gate's refusal of a run whose reviewer stopped; why it
// stopped follows.
const ReviewerStoppedReason = "the reviewer stopped with no recommendations for these commits: "
