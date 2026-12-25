package publish

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"unicode"
)

// A run with a review stage has its changes read by a reviewer agent before they are published
// (spec §9.2, ADR 0029). The reviewer runs sandboxed, and writes its recommendations in a file of
// its own directory, which refresh reads as hostile input, as it reads a worker's report: decoded
// strictly under a size cap, a bounded count of items, each with a class from a fixed set, a path
// inside the checkout and a text cut down to plain text with no link, and each commit a full
// commit id.

// RecommendationsFile is the reviewer's file in its working directory (sandbox.ReviewDir).
const RecommendationsFile = "recommendations.json"

// The limits on a recommendations file. A file over any of them is refused as a whole. The items
// are few and short enough that a PR body listing them all, and naming the blocking ones again
// past `--force`, stays under GitHub's 65536 characters beside a report's body.
const (
	MaxRecommendationsSize = 64 << 10 // bytes of the file
	MaxRecommendations     = 20
	MaxRecommendationText  = 500 // runes
	MaxRecommendationPath  = 200 // bytes
	MaxRecommendationLine  = 10_000_000
)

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
	Text  string `json:"text"` // plain text, its links removed, after ParseRecommendations
}

// String is r on one line, `file:line: text`.
func (r Recommendation) String() string {
	return r.File + ":" + strconv.Itoa(r.Line) + ": " + r.Text
}

// Recommendations is a reviewer's file, decoded and checked by ParseRecommendations.
type Recommendations struct {
	Items   []Recommendation `json:"items"`
	Commits []string         `json:"commits"` // the commits it read, as full commit ids
}

// Blocking is the blocking items, in order.
func (r Recommendations) Blocking() []Recommendation {
	var out []Recommendation
	for _, i := range r.Items {
		if i.Class == Blocking {
			out = append(out, i)
		}
	}
	return out
}

// RecommendationsFormat describes the file a reviewer writes: its name, atomic write and JSON
// shape, generated from the constants and struct fields ParseRecommendations enforces.
func RecommendationsFormat() string {
	return fmt.Sprintf(
		"When you have read the changes, write your recommendations to `%s` in your working directory, "+
			"as one JSON object written to a temporary file there and renamed into place: "+
			"{%q: [{%q: %q or %q, %q: \"<path relative to the checkout's root>\", %q: <line, from 1>, %q: \"<plain text, no links>\"}], "+
			"%q: [\"<each commit id above, in full>\"]}. "+
			"A %s item must be fixed before the changes are published; an %s item is listed for the developer. "+
			"With nothing to recommend, %q is an empty list. "+
			"At most %d items, each text at most %d characters, the file at most %d bytes.",
		RecommendationsFile,
		jsonField[Recommendations]("Items"), jsonField[Recommendation]("Class"), Blocking, Advice,
		jsonField[Recommendation]("File"), jsonField[Recommendation]("Line"), jsonField[Recommendation]("Text"),
		jsonField[Recommendations]("Commits"),
		Blocking, Advice,
		jsonField[Recommendations]("Items"),
		MaxRecommendations, MaxRecommendationText, MaxRecommendationsSize,
	)
}

// ParseRecommendations decodes and checks data, a recommendations file's content. Every text is
// sanitised. Whether the commits are the run's is the review gate's to judge. An error says which
// check failed, phrased to follow "the reviewer's recommendations", without echoing the content.
func ParseRecommendations(data []byte) (Recommendations, error) {
	var none Recommendations
	if len(data) > MaxRecommendationsSize {
		return none, fmt.Errorf("are over %d bytes", MaxRecommendationsSize)
	}
	var r Recommendations
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&r); err != nil {
		return none, fmt.Errorf("do not decode: %s", decodeReason(err))
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return none, errors.New("have more after their one object")
	}
	if r.Items == nil {
		return none, errors.New("have no list of items")
	}
	if len(r.Items) > MaxRecommendations {
		return none, fmt.Errorf("hold %d items, at most %d", len(r.Items), MaxRecommendations)
	}
	for i, item := range r.Items {
		at := func(why string) (Recommendations, error) { return none, fmt.Errorf("item %d: %s", i+1, why) }
		switch {
		case item.Class != Blocking && item.Class != Advice:
			return at(fmt.Sprintf("the class is neither %s nor %s", Blocking, Advice))
		case !insideCheckout(item.File):
			return at("the file is not a path inside the checkout")
		case item.Line < 1 || item.Line > MaxRecommendationLine:
			return at("the line is not a line number")
		case len([]rune(item.Text)) > MaxRecommendationText:
			return at(fmt.Sprintf("the text is over %d characters", MaxRecommendationText))
		}
		if r.Items[i].Text = plainText(item.Text, MaxRecommendationText); r.Items[i].Text == "" {
			return at("there is no text")
		}
	}
	if len(r.Commits) == 0 || len(r.Commits) > MaxChanges {
		return none, fmt.Errorf("name %d commits: 1 to %d", len(r.Commits), MaxChanges)
	}
	for i, c := range r.Commits {
		if !commitID(c) {
			return none, fmt.Errorf("name a commit %d that is not a full commit id", i+1)
		}
	}
	return r, nil
}

// insideCheckout reports whether p names a file under the checkout's root, in its one clean,
// slash-separated form, with nothing that would break out of where it is shown: a code span in a
// PR, a record's summary.
func insideCheckout(p string) bool {
	return p != "" && p != "." && len(p) <= MaxRecommendationPath && path.Clean(p) == p && filepath.IsLocal(p) &&
		!strings.ContainsFunc(p, func(r rune) bool {
			return unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || r == '`' || r == '\\' || r == '<' || r == '>'
		}) &&
		!strings.Contains(p, "[[") && !strings.Contains(p, "]]") && !urlish(p)
}

// commitID reports whether s is a full commit id: 40 or 64 lowercase hex digits.
func commitID(s string) bool {
	if len(s) != 40 && len(s) != 64 {
		return false
	}
	return strings.Trim(s, "0123456789abcdef") == ""
}

const (
	recommendationsStart = "<!-- quartermaster-recommendations -->"
	recommendationsEnd   = "<!-- /quartermaster-recommendations -->"
)

// WithRecommendations is a PR's body with a "Review" section listing every item of list at its
// end, under the publisher's text rules: no mention, no closing of an issue, no raw HTML. An
// empty list leaves body as it is.
func WithRecommendations(body string, list []Recommendation) string {
	if len(list) == 0 {
		return body
	}
	var b strings.Builder
	b.WriteString(recommendationsStart + "\n## Review recommendations\n\n")
	for _, r := range list {
		text, _ := neutralise(r.Text, Refs{})
		b.WriteString("- **" + string(r.Class) + "** `" + r.File + ":" + strconv.Itoa(r.Line) + "`: " + text + "\n")
	}
	b.WriteString(recommendationsEnd)
	return strings.TrimRight(body, "\r\n") + "\n\n" + b.String() + "\n"
}
