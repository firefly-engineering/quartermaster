package publish

import (
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
)

// A review with recommendations is answered by an implementer in the run's checkout (the respond
// stage, spec §9.2, ADR 0029): it reads the recommendations from AskedFile, and its report says
// for each what it did. The record keeps every round's recommendations with their answers
// ([ReviewItem]); an item is numbered by its place in that list, from 1, over the whole run, so
// a report that answers an earlier round is never taken for one of this round.

// AskedFile is the file in the run's checkout holding the recommendations an implementer answers.
const AskedFile = ReportDir + "/recommendations.json"

// RefusalFile is the file in the run's checkout saying why the publisher refused a run that the
// developer sent back.
const RefusalFile = ReportDir + "/refusal.txt"

// MaxReason is the runes of a response's reason.
const MaxReason = 500

// Response is a report's answer to one recommendation.
type Response struct {
	Item   int    `json:"item"`
	Answer Answer `json:"did"`
	Reason string `json:"reason"` // plain text with no link, after ParseReport
}

// SetRound is items with recs, a review's, as those of round, the last one.
func SetRound(items []ReviewItem, round int, recs []Recommendation) []ReviewItem {
	out := slices.DeleteFunc(slices.Clone(items), func(i ReviewItem) bool { return i.Round >= round })
	for _, r := range recs {
		out = append(out, ReviewItem{Round: round, Recommendation: r})
	}
	return out
}

// LastAnswered is the recommendations the last response before round answered, none when there was
// no response. The last response is that of the latest earlier round with an answer: a review
// replaced before it was answered has none.
func LastAnswered(items []ReviewItem, round int) []Recommendation {
	last := 0
	for _, i := range items {
		if i.Round < round && i.Answer != "" {
			last = max(last, i.Round)
		}
	}
	var out []Recommendation
	for _, i := range items {
		if i.Round == last && i.Answer != "" {
			out = append(out, i.Recommendation)
		}
	}
	return out
}

// ResponseDue reports whether the review of round asks something new: an item that the last
// response did not answer, told by class, file and text (a line moves as code does). A review with
// nothing new ends the loop.
func ResponseDue(items []ReviewItem, round int) bool {
	last := LastAnswered(items, round)
	answered := func(r Recommendation) bool {
		return slices.ContainsFunc(last, func(l Recommendation) bool {
			return l.Class == r.Class && l.File == r.File && l.Text == r.Text
		})
	}
	return slices.ContainsFunc(items, func(i ReviewItem) bool { return i.Round == round && !answered(i.Recommendation) })
}

// FinalReview reports whether the review of round, of a run capped at rounds of them, is its final
// one (ADR 0029): the last the cap allows, and one that follows a response, an item of an earlier
// round with an answer. Nobody answers it, so it keeps blocking recommendations only. A review that
// follows no response, a project's only one too, is not final: its advice is the only advice given.
func FinalReview(items []ReviewItem, round, rounds int) bool {
	return round >= rounds && len(LastAnswered(items, round)) > 0
}

// answeredItem is one entry of what AnsweredRecommendations makes.
type answeredItem struct {
	asked
	Round  int    `json:"round"`
	Answer Answer `json:"did"`
	Reason string `json:"reason,omitempty"`
}

// AnsweredRecommendations is what a final review of round is given of the rounds before it, as a
// file: each item that was answered, with its answer.
func AnsweredRecommendations(items []ReviewItem, round int) ([]byte, error) {
	var out struct {
		Recommendations []answeredItem `json:"recommendations"`
	}
	for n, i := range items {
		if i.Round < round && i.Answer != "" {
			out.Recommendations = append(out.Recommendations, answeredItem{asked{n + 1, i.Recommendation}, i.Round, i.Answer, i.Reason})
		}
	}
	return json.MarshalIndent(out, "", "  ")
}

// asked is one entry of AskedFile.
type asked struct {
	Item int `json:"item"`
	Recommendation
}

// AskedRecommendations is AskedFile's content for the recommendations of round.
func AskedRecommendations(items []ReviewItem, round int) ([]byte, error) {
	return askedFile(items, func(i ReviewItem) bool { return i.Round == round })
}

// BlockingRecommendations is AskedFile's content for the open blocking items of round, nil when
// there is none.
func BlockingRecommendations(items []ReviewItem, round int) ([]byte, error) {
	open := func(i ReviewItem) bool { return i.OpenBlocking(round) }
	if !slices.ContainsFunc(items, open) {
		return nil, nil
	}
	return askedFile(items, open)
}

func askedFile(items []ReviewItem, of func(ReviewItem) bool) ([]byte, error) {
	var out struct {
		Recommendations []asked `json:"recommendations"`
	}
	for n, i := range items {
		if of(i) {
			out.Recommendations = append(out.Recommendations, asked{n + 1, i.Recommendation})
		}
	}
	return json.MarshalIndent(out, "", "  ")
}

// ResponsesFormat describes what a report adds when it answers AskedFile.
func ResponsesFormat() string {
	return fmt.Sprintf(
		"This report also carries %q: [{%q: <the item's number>, %q: %q or %q, %q: \"<plain text, no links, at most %d characters>\"}], "+
			"exactly one for every item of `%s` and no other. %s is for an item whose change you made; "+
			"%s says why you did not make it, and needs a reason. A %s item may not be declined: a report that declines one is refused.",
		jsonField[Report]("Responses"), jsonField[Response]("Item"), jsonField[Response]("Answer"), AnswerDone, AnswerDeclined,
		jsonField[Response]("Reason"), MaxReason, AskedFile, AnswerDone, AnswerDeclined, Blocking)
}

// parseResponses checks a report's responses by themselves and cuts their reasons to plain text.
func parseResponses(list []Response) error {
	if len(list) > MaxRecommendations {
		return fmt.Errorf("%d responses, at most %d", len(list), MaxRecommendations)
	}
	seen := map[int]bool{}
	for i, r := range list {
		switch {
		case r.Answer != AnswerDone && r.Answer != AnswerDeclined:
			return fmt.Errorf("response %d: it is neither %s nor %s", i+1, AnswerDone, AnswerDeclined)
		case r.Item < 1:
			return fmt.Errorf("response %d: not an item number", i+1)
		case seen[r.Item]:
			return fmt.Errorf("response %d: item %d is answered twice", i+1, r.Item)
		}
		seen[r.Item] = true
		list[i].Reason = plainText(r.Reason, MaxReason)
		if r.Answer == AnswerDeclined && list[i].Reason == "" {
			return fmt.Errorf("response %d: a declined item needs a reason", i+1)
		}
	}
	return nil
}

// ApplyResponses is items with the responses of a report answering round: exactly one for each
// item of it, none declining a blocking one.
func ApplyResponses(items []ReviewItem, round int, responses []Response) ([]ReviewItem, error) {
	out := slices.Clone(items)
	answered := map[int]bool{}
	for _, r := range responses {
		n := r.Item - 1
		if n < 0 || n >= len(out) || out[n].Round != round {
			return nil, fmt.Errorf("item %d was not asked", r.Item)
		}
		if r.Answer == AnswerDeclined && out[n].Class == Blocking {
			return nil, fmt.Errorf("item %d is %s and may not be declined", r.Item, Blocking)
		}
		out[n].Answer, out[n].Reason = r.Answer, r.Reason
		answered[n] = true
	}
	for n, i := range out {
		if i.Round == round && !answered[n] {
			return nil, errors.New("item " + strconv.Itoa(n+1) + " has no response")
		}
	}
	return out, nil
}

const (
	recommendationsStart = "<!-- quartermaster-recommendations -->"
	recommendationsEnd   = "<!-- /quartermaster-recommendations -->"
)

const (
	// maxBody is the characters GitHub takes in a PR's body.
	maxBody = 65536
	// followupsRoom is what is left of it for the follow-ups added after the recommendations.
	followupsRoom = 2048
)

// WithRecommendations is a PR's body with a "Review recommendations" section at its end, listing
// every item of earlier, those of the runs before, marked so, then every item of items, the
// run's own, each with its round and its response, under the publisher's text rules: no mention,
// no closing of an issue, no raw HTML. Two empty lists leave body as it is. Lists that would take
// the body past GitHub's limit have the earlier items' texts cut short, then the oldest of those
// left out, and only then the same done to the run's own, saying how many are left out. notKept is
// how much advice of the run's final review was not kept, said in a line when there was any.
func WithRecommendations(body string, earlier, items []ReviewItem, notKept int) string {
	if len(earlier)+len(items)+notKept == 0 {
		return body
	}
	body = strings.TrimRight(body, "\r\n") + "\n\n"
	room := maxBody - followupsRoom - utf8.RuneCountInString(body)
	for s := range sections(earlier, items, notKept) {
		if utf8.RuneCountInString(s) <= room {
			return body + s
		}
	}
	return body
}

// sections yields the "Review recommendations" section of the lists, each one no longer than
// the one before.
func sections(earlier, items []ReviewItem, notKept int) iter.Seq[string] {
	const full, short, shortest = MaxRecommendationText, 200, 60
	return func(yield func(string) bool) {
		for _, cut := range []int{full, short, shortest} {
			if !yield(section(earlier, items, notKept, cut, full, 0)) {
				return
			}
		}
		for left := 1; left <= len(earlier); left++ {
			if !yield(section(earlier[left:], items, notKept, shortest, full, left)) {
				return
			}
		}
		for _, cut := range []int{short, shortest} {
			if !yield(section(nil, items, notKept, 0, cut, len(earlier))) {
				return
			}
		}
		for left := 1; left <= len(items); left++ {
			if !yield(section(nil, items[left:], notKept, 0, shortest, len(earlier)+left)) {
				return
			}
		}
	}
}

// section is the "Review recommendations" section listing earlier, each text and reason cut to
// earlierCut runes, then items, theirs cut to cut, after left older ones left out, and before the
// count of advice not kept.
func section(earlier, items []ReviewItem, notKept, earlierCut, cut, left int) string {
	var b strings.Builder
	b.WriteString(recommendationsStart + "\n## Review recommendations\n\n")
	if left > 0 {
		fmt.Fprintf(&b, "%d earlier recommendations do not fit here: the work item's record has them.\n\n", left)
	}
	writeItems(&b, earlier, "earlier run, ", earlierCut)
	writeItems(&b, items, "", cut)
	if notKept > 0 {
		fmt.Fprintf(&b, "\nfinal review: %d advice not kept\n", notKept)
	}
	b.WriteString(recommendationsEnd + "\n")
	return b.String()
}

// writeItems lists items, mark before each one's round, each text and reason cut to limit runes.
func writeItems(b *strings.Builder, items []ReviewItem, mark string, limit int) {
	text := func(s string) string {
		if r := []rune(s); len(r) > limit {
			s = string(r[:limit]) + "..."
		}
		// Shown after other words on its line, it is judged so: alone, its start could read as a
		// block (a fence, a link definition), where a mention needs no neutralising.
		s, _ = neutralise("x "+s, Refs{})
		return strings.TrimPrefix(s, "x ")
	}
	for _, i := range items {
		fmt.Fprintf(b, "- **%s** `%s:%d` (%sround %d): %s\n", i.Class, i.File, i.Line, mark, i.Round, text(i.Text))
		switch {
		case i.Answer == "":
			b.WriteString("  - open\n")
		case i.Reason == "":
			b.WriteString("  - " + string(i.Answer) + "\n")
		default:
			b.WriteString("  - " + string(i.Answer) + ": " + text(i.Reason) + "\n")
		}
	}
}
